// Package telegram is Iona's Telegram frontend. It long-polls the Bot API,
// hands the owner's messages to one conversation, and sends each run's
// outcome back to the owner's chat.
package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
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
	cfg.Log = &lockedWriter{w: cfg.Log} // the main goroutine and the sender both log
	unlock, err := lockState(cfg.StateFile)
	if err != nil {
		return err
	}
	defer unlock() // after the sender stopped, which may still save the record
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
	if cfg.Owner != 0 { // with no owner, answers wait for one rather than go to nobody
		snd := &sender{api: s.api, h: cfg.Harness, state: state, chat: cfg.Owner, live: s.live, pace: cfg.pace, log: cfg.Log}
		workers.Go(func() { snd.run(sendCtx) })
	}

	err = s.serve(sctx)
	closeErr := s.close()
	stopSending()
	workers.Wait()
	if err == nil && errors.Is(context.Cause(sctx), errStopped) {
		err = closeErr
	}
	return err
}

// lockState takes a lock that only one Run of an installation holds, so a
// new process never shares the state file with an old one that is still
// finishing a send. The kernel releases it when the process dies.
func lockState(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s is in use by another iona telegram", path)
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() { f.Close() }, nil // closing the file releases the lock
}

// lockedWriter lets goroutines share a writer.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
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

// runs returns how many runs the conversation has, and whether the last
// one goes on.
func (s *session) runs() (n int, busy bool, err error) {
	conv, err := s.cfg.Harness.Read(s.conv.ID())
	if errors.Is(err, durable.ErrNotFound) {
		return 0, false, nil // nothing was sent to it yet
	}
	if err != nil {
		return 0, false, err
	}
	n = len(conv.Runs)
	return n, n > 0 && conv.Runs[n-1].StopReason == "", nil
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
			if ae, isAPI := errors.AsType[*apiError](err); isAPI {
				backoff = max(backoff, ae.RetryAfter)
			}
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
		_, busy, err := s.runs()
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
// goes on, because a closed conversation's run would never end. It also
// refuses until every ended run's outcome reached the owner, so that the
// sender, which finishes one conversation before it moves on, never skips
// one that /new replaced. A conversation with no runs has nothing to
// deliver, and the one before it was delivered when it was replaced.
func (s *session) renew() error {
	n, busy, err := s.runs()
	if err != nil {
		return err
	}
	if busy {
		s.live.notice("An answer is being written. Send /stop first, then /new.")
		return nil
	}
	if p := s.state.delivered(); n > 0 && (p.Conv != s.conv.ID().String() || p.Runs < n) {
		s.live.notice("Earlier answers are still being sent. Send /new again once they arrive.")
		return nil
	}
	if err := s.close(); err != nil {
		return err
	}
	s.live.newRun() // the old reader may have missed its run's end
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
