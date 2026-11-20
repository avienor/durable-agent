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
	s := &session{cfg: cfg, api: newBotAPI(cfg.apiURL, cfg.Token), state: state, ended: make(chan struct{}, 1)}
	sctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	if err := s.open(sctx, stop); err != nil {
		return err
	}

	var workers sync.WaitGroup
	stopSending := make(chan struct{})
	if cfg.pace == 0 {
		cfg.pace = time.Second
	}
	snd := &sender{api: s.api, h: cfg.Harness, state: state, chat: cfg.Owner, wake: s.ended, pace: cfg.pace, log: cfg.Log}
	workers.Go(func() { snd.run(stopSending) })

	err = s.serve(sctx)
	closeErr := s.close()
	close(stopSending)
	workers.Wait()
	if err == nil && errors.Is(context.Cause(sctx), errStopped) {
		err = closeErr
	}
	return err
}

// session is the main goroutine's state. Only it touches conv and offset.
type session struct {
	cfg    Config
	api    *botAPI
	state  *stateFile
	conv   *durable.Conv
	reader chan struct{} // closed when conv's reader has returned
	ended  chan struct{} // cap 1: a run ended, so the sender has work
	offset int64         // the next getUpdates offset
}

// open opens the conversation the state file names, or a new one, records
// it as current before anything is sent to it, and starts its reader. stop
// ends the session if the conversation's work stops on its own.
func (s *session) open(ctx context.Context, stop context.CancelCauseFunc) error {
	c, err := s.openConv()
	if err != nil {
		return err
	}
	if err := s.state.setCurrent(c.ID().String()); err != nil {
		c.Close()
		return err
	}
	s.conv, s.reader = c, make(chan struct{})
	fmt.Fprintf(s.cfg.Log, "telegram: conversation %s, answering user %d\n", c.ID(), s.cfg.Owner)
	go func() {
		defer close(s.reader)
		readEvents(c.Events(), s.ended)
		stop(errStopped)
	}()
	return nil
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

// close closes the conversation, without ending a run going on, and waits
// for its reader.
func (s *session) close() error {
	err := s.conv.Close()
	<-s.reader
	return err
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
	default:
		fmt.Fprintln(s.cfg.Log, "telegram: ignored", a.who)
		return nil
	}
}

// readEvents takes events until they end. It makes no call that can wait,
// because each event it has not taken holds up the run. A run's end wakes
// the sender through ended.
func readEvents(events <-chan durable.Event, ended chan<- struct{}) {
	for ev := range events {
		switch ev.(type) {
		case durable.RunAnswered, durable.RunAborted, durable.RunFailed:
			select {
			case ended <- struct{}{}:
			default: // a wake is already waiting
			}
		}
	}
}
