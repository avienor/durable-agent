// Package telegram is Iona's Telegram frontend. It long-polls the Bot API,
// hands the owner's messages to one conversation, and sends each run's
// outcome back to the owner's chat.
package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/avienor/iona/internal/durable"
)

// Config is what Run serves with.
type Config struct {
	Token     string           // the bot's token, from BotFather
	Owner     int64            // the owner's Telegram user ID; 0 answers nobody and logs who wrote
	Harness   *durable.Harness // open, with the tools runs may call
	Model     string           // the model a new conversation asks
	StateFile string           // the current conversation and how far its answers reached Telegram
	Log       io.Writer        // one line per notable thing; nil discards

	apiURL string        // the Bot API; empty is https://api.telegram.org
	pace   time.Duration // the least time between two sends to the chat; 0 is a second
}

// errStopped is why the session's context ends when the conversation's
// work stopped on its own.
var errStopped = errors.New("the conversation stopped")

// Run serves the owner until ctx is done, then closes the conversation and
// returns nil. A run going on stays unfinished and goes on at the next Run.
// Run fails if the conversation is busy, Telegram refuses the token,
// another poller or a webhook holds the bot, or the conversation's work
// stops on its own.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	state, err := loadState(cfg.StateFile)
	if err != nil {
		return err
	}
	sctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	s := &session{cfg: cfg, api: newBotAPI(cfg.apiURL, cfg.Token), state: state, stop: stop, live: newLive()}
	c, err := s.openConv()
	if err != nil {
		return err
	}
	if err := s.use(c); err != nil {
		return err
	}

	var workers sync.WaitGroup
	sendCtx, stopSending := context.WithCancel(context.Background())
	if cfg.pace == 0 {
		cfg.pace = time.Second
	}
	snd := &sender{api: s.api, h: cfg.Harness, state: state, chat: cfg.Owner, live: s.live, pace: cfg.pace, log: cfg.Log}
	workers.Go(func() { snd.run(sendCtx) })

	err = s.serve(sctx)
	closeErr := s.close()
	stopSending()
	workers.Wait()
	if err == nil && errors.Is(context.Cause(sctx), errStopped) {
		err = closeErr
	}
	return err
}

// session is the main goroutine's state. Only it touches conv and offset.
type session struct {
	cfg     Config
	api     *botAPI
	state   *stateFile
	stop    context.CancelCauseFunc // ends the session, with errStopped when the conversation stopped on its own
	conv    *durable.Conv
	reader  chan struct{} // closed when conv's reader has returned
	closing *atomic.Bool  // set before conv is closed on purpose
	live    *live         // the reader's news for the sender
	offset  int64         // the next getUpdates offset
}

// openConv opens the current conversation. One the state file names but
// the store lacks never got an input, so a new one replaces it.
func (s *session) openConv() (*durable.Conv, error) {
	if cur := s.state.current(); cur != "" {
		id, err := durable.ParseID(cur)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.cfg.StateFile, err)
		}
		c, err := s.cfg.Harness.Open(id, "")
		if !errors.Is(err, durable.ErrNotFound) {
			return c, err
		}
	}
	return s.cfg.Harness.Open(durable.ID{}, s.cfg.Model)
}

// use makes c the current conversation: it records c in the state file
// before anything is sent to it, and starts its reader.
func (s *session) use(c *durable.Conv) error {
	if err := s.state.setCurrent(c.ID().String()); err != nil {
		c.Close()
		return err
	}
	reader, closing := make(chan struct{}), new(atomic.Bool)
	s.conv, s.reader, s.closing = c, reader, closing
	fmt.Fprintf(s.cfg.Log, "telegram: conversation %s, answering user %d\n", c.ID(), s.cfg.Owner)
	go func() {
		defer close(reader)
		s.live.readEvents(c.Events())
		if !closing.Load() {
			s.stop(errStopped)
		}
	}()
	return nil
}

// close closes the conversation, without ending a run going on, and waits
// for its reader.
func (s *session) close() error {
	s.closing.Store(true)
	err := s.conv.Close()
	<-s.reader
	return err
}

// busy reports whether the conversation has a run going on.
func (s *session) busy() (bool, error) {
	conv, err := s.cfg.Harness.Read(s.conv.ID())
	if errors.Is(err, durable.ErrNotFound) {
		return false, nil // nothing was sent to it yet
	}
	if err != nil {
		return false, err
	}
	return len(conv.Runs) > 0 && conv.Runs[len(conv.Runs)-1].StopReason == "", nil
}

// serve takes the owner's updates one at a time until ctx is done. Asking
// for the next update confirms the one before, so an update is confirmed
// only after it was handled.
func (s *session) serve(ctx context.Context) error {
	backoff := time.Duration(0)
	for {
		u, ok, err := s.api.next(ctx, s.offset)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			if ae, isAPI := errors.AsType[*apiError](err); isAPI && ae.fatal() {
				return err
			}
			fmt.Fprintln(s.cfg.Log, "telegram:", err)
			backoff = min(max(2*backoff, time.Second), time.Minute)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
			continue
		}
		backoff = 0
		if !ok {
			continue
		}
		if err := s.handle(classify(u, s.cfg.Owner)); err != nil {
			return err // the update stays unconfirmed, so Telegram sends it again
		}
		s.offset = u.UpdateID + 1
	}
}

// handle carries out one update's action.
func (s *session) handle(a action) error {
	switch a.kind {
	case actSend:
		_, err := s.conv.Send(a.input)
		return err
	case actStart:
		s.live.notice("Iona is listening. /stop ends the answer being written; /new starts a new conversation.")
		return nil
	case actStop:
		busy, err := s.busy()
		if err != nil || !busy {
			s.live.notice("Nothing to stop.")
			return err
		}
		return s.conv.Abort() // the run's end reaches the owner as its outcome
	case actNew:
		return s.renew()
	default:
		fmt.Fprintln(s.cfg.Log, "telegram: ignored", a.who)
		return nil
	}
}

// renew replaces the conversation with a new one. It refuses while a run
// goes on, because a closed conversation's run would never end and its
// outcome would never reach the owner.
func (s *session) renew() error {
	busy, err := s.busy()
	if err != nil {
		return err
	}
	if busy {
		s.live.notice("An answer is being written. Send /stop first, then /new.")
		return nil
	}
	if err := s.close(); err != nil {
		return err
	}
	c, err := s.cfg.Harness.Open(durable.ID{}, s.cfg.Model)
	if err != nil {
		return err
	}
	if err := s.use(c); err != nil {
		return err
	}
	s.live.notice("New conversation.")
	return nil
}
