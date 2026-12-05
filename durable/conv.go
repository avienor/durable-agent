package durable

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/avienor/durable-agent/model"
)

var (
	errClosed  = errors.New("conversation closed")
	errAborted = errors.New("aborted by the user")
)

// EffortError is an effort that the model a conversation asks does not
// take: one Open was given, or the one the last run asked at.
type EffortError struct {
	Model  string
	Effort model.Effort
	Takes  []model.Effort // empty for a model that does not reason
}

func (e *EffortError) Error() string {
	if len(e.Takes) == 0 {
		return fmt.Sprintf("model %s takes no reasoning effort, not %q", e.Model, e.Effort)
	}
	takes := make([]string, len(e.Takes))
	for i, t := range e.Takes {
		takes[i] = string(t)
	}
	return fmt.Sprintf("model %s does not take reasoning effort %q; it takes %s", e.Model, e.Effort, strings.Join(takes, ", "))
}

func closed(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errClosed)
}

type Conv struct {
	h  *Harness
	id ID
	choice
	resumed bool
	unlock  func()

	events chan Event
	wake   chan struct{}
	ctx    context.Context
	cancel context.CancelCauseFunc
	done   chan struct{}
	err    error
	once   sync.Once

	admit   sync.RWMutex
	closing bool

	mu      sync.Mutex
	running int64
	stopRun context.CancelCauseFunc
}

// Open opens conversation id for a frontend, or a new conversation for the
// zero ID, which is stored with its first input. The runs Send starts ask
// the model slug at effort. An empty slug is the model the conversation's
// last run asked. An empty effort is that run's effort while the model
// stays the same, and otherwise leaves the choice to the server, as in a
// new conversation. Open takes the conversation's lock, which Close
// releases, so it fails with ErrBusy while another process has the
// conversation open.
//
// When the model or effort differs from the last run's, Open checks the
// effort against Config.Efforts and fails with an *EffortError for one the
// model does not list. ctx bounds only that check.
//
// A run that a crash or a Close left unfinished goes on at once, at the
// model and effort it started with. Its cut-off attempt counts as failed,
// and a cut-off tool call runs again only if its tool is replay-safe.
func (h *Harness) Open(ctx context.Context, id ID, slug string, effort model.Effort) (*Conv, error) {
	ch := choice{model: slug, effort: effort}
	fresh := id == (ID{})
	if fresh {
		if slug == "" {
			return nil, errors.New("a new conversation needs a model")
		}
		// Before the lock, whose file stays after a refusal.
		if err := h.checkEffort(ctx, ch); err != nil {
			return nil, err
		}
		id = newID()
	} else if err := exists(h.db, id); err != nil {
		return nil, err
	}
	unlock, err := h.lock(id)
	if err != nil {
		return nil, err
	}
	if !fresh {
		var last choice
		if last, err = h.lastChoice(id); err == nil {
			ch.model = cmp.Or(slug, last.model)
			if effort == "" && ch.model == last.model {
				ch.effort = last.effort
			}
			if ch != last {
				err = h.checkEffort(ctx, ch)
			}
		}
	}
	var r run
	var resumed bool
	if err == nil {
		r, resumed, err = h.openRun(id)
	}
	if err == nil && resumed {
		err = h.adoptDir(h.db, id)
	}
	if err != nil {
		unlock()
		return nil, err
	}

	cctx, cancel := context.WithCancelCause(context.Background())
	c := &Conv{
		h: h, id: id, choice: ch, resumed: resumed, unlock: unlock,
		events: make(chan Event), wake: make(chan struct{}, 1),
		ctx: cctx, cancel: cancel, done: make(chan struct{}),
	}
	go c.loop(r)
	return c, nil
}

func (h *Harness) checkEffort(ctx context.Context, ch choice) error {
	if ch.effort == "" || h.cfg.Efforts == nil {
		return nil
	}
	takes, err := h.cfg.Efforts(ctx, ch.model)
	if err != nil {
		return err
	}
	if !slices.Contains(takes, ch.effort) {
		return &EffortError{Model: ch.model, Effort: ch.effort, Takes: takes}
	}
	return nil
}

// ID for a new conversation names nothing stored until the first Send.
func (c *Conv) ID() ID { return c.id }

// Resumed reports whether Open found an unfinished run, which the
// conversation goes on with before anything else.
func (c *Conv) Resumed() bool { return c.resumed }

// Events has no buffer: a run waits until the frontend takes each event.
// It is closed once the conversation's work has stopped, after Close or
// after a failure that Close then returns.
func (c *Conv) Events() <-chan Event { return c.events }

// Input is what a frontend sends to a conversation. A conversation stores
// an input with a given key once, so a frontend that cannot tell whether an
// earlier Send was stored, such as one that crashed before it marked the
// message as handled, can send it again.
type Input struct {
	Text string
	Key  string    // empty for an input that needs no key
	Sent time.Time // zero means now, so Send stores the time it stores the input

	// Compact asks for a compaction instead of sending Text to the model:
	// the turns before the input joins are summarized, and later requests
	// send the summary in their place. Text is then what the summary should
	// keep, or empty. It joins, waits and is dropped like any input.
	Compact bool
}

// Send stores in as the user's next input and returns once it is
// committed, without waiting for any run. With no run going on, the input
// starts one, and InputJoined is its first event. During a run, the input
// waits: InputQueued reports it, and it joins the run after the current tool
// round, or starts the next run if this one answers first. If the run ends
// without an answer before the input joins, InputDropped reports that it was
// never sent.
//
// An input whose key the conversation already holds is not stored again:
// Send returns the stored input's ID, and no event reports it.
func (c *Conv) Send(in Input) (InputID, error) {
	if in.Text == "" && !in.Compact {
		return InputID{}, errors.New("an input needs text")
	}
	c.admit.RLock()
	defer c.admit.RUnlock()
	if c.closing {
		return InputID{}, errClosed
	}
	_, id, err := c.h.accept(c.id, in, c.choice)
	if err != nil {
		return InputID{}, err
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return id, nil
}

// Abort stops the run going on: the run ends as aborted, and its events
// end with RunAborted. The mark that the user stopped it is committed
// before anything stops, so a crash in between still ends the run as
// aborted, and a run that has not started its work yet ends at its start.
// An answer the model had finished before the mark committed is not undone:
// the run ends as answered, but the inputs waiting on it are dropped. With
// no run going on, Abort does nothing.
func (c *Conv) Abort() error {
	c.admit.RLock()
	defer c.admit.RUnlock()
	if c.closing {
		return errClosed
	}
	run, err := c.h.abortOpenRun(c.id)
	if err != nil || run == 0 {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running == run {
		c.stopRun(errAborted)
	}
	return nil
}

// Close stops the conversation's work without ending its run: a run going
// on stays unfinished, as after a crash, and goes on the next time the
// conversation is opened. Close waits until the work has stopped and Events
// is closed, then releases the lock. A Send or Abort that started before
// Close finishes first, and one that starts after it fails. Close returns
// the failure that stopped the work earlier, if one did.
func (c *Conv) Close() error {
	c.admit.Lock()
	c.closing = true
	c.admit.Unlock()
	c.cancel(errClosed)
	<-c.done
	c.once.Do(c.unlock)
	return c.err
}

func (c *Conv) loop(resume run) {
	defer close(c.done)
	defer close(c.events)
	if err := c.work(resume); !errors.Is(err, errClosed) {
		c.err = err
	}
}

func (c *Conv) work(resume run) error {
	if c.resumed {
		if err := c.goOn(resume, true); err != nil {
			return err
		}
	}
	for {
		r, found, err := c.h.openRun(c.id)
		if err != nil {
			return err
		}
		if found {
			if err := c.goOn(r, false); err != nil {
				return err
			}
			continue
		}
		select {
		case <-c.wake:
		case <-c.ctx.Done():
			return errClosed
		}
	}
}

func (c *Conv) goOn(r run, resumed bool) error {
	ctx, stop := context.WithCancelCause(c.ctx)
	defer stop(nil)
	c.mu.Lock()
	c.running, c.stopRun = r.id, stop
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running, c.stopRun = 0, nil
		c.mu.Unlock()
	}()

	f := &frontend{emit: c.emit, wake: c.wake, choice: c.choice}
	var end Event
	var err error
	if resumed {
		end, err = c.h.recover(r, f)
	} else {
		err = c.h.reportJoined(r, 0, f.emit)
	}
	if err == nil && end == nil {
		end, err = c.h.drive(ctx, c.id, r, f)
	}
	if err == nil {
		err = c.h.reportDropped(r, f.emit)
	}
	if err != nil {
		return err
	}
	return c.emit(end)
}

func (c *Conv) emit(ev Event) error {
	select {
	case c.events <- ev:
		return nil
	case <-c.ctx.Done():
		return errClosed
	}
}

type frontend struct {
	emit   func(Event) error
	wake   <-chan struct{}
	queued int64
	choice // the next run's, for inputs that wait
}

func (h *Harness) reportQueued(r run, f *frontend) error {
	ins, err := inputs(h.db, r.id)
	if err != nil {
		return err
	}
	return f.queue(ins)
}

func (f *frontend) queue(ins []input) error {
	for _, in := range ins {
		if in.state != inputWaiting || in.id <= f.queued {
			continue
		}
		f.queued = in.id
		if err := f.emit(InputQueued{Input: InputID{in.id}, Text: in.text, Compact: in.compact}); err != nil {
			return err
		}
	}
	return nil
}

func (h *Harness) reportJoined(r run, n int, emit func(Event) error) error {
	return h.reportInputs(r, emit, func(in input) Event {
		if in.state != inputJoined || in.after != n {
			return nil
		}
		return InputJoined{Input: InputID{in.id}}
	})
}

func (h *Harness) reportDropped(r run, emit func(Event) error) error {
	return h.reportInputs(r, emit, func(in input) Event {
		if in.state != inputDropped {
			return nil
		}
		return InputDropped{Input: InputID{in.id}}
	})
}

func (h *Harness) reportInputs(r run, emit func(Event) error, event func(input) Event) error {
	ins, err := inputs(h.db, r.id)
	if err != nil {
		return err
	}
	for _, in := range ins {
		if ev := event(in); ev != nil {
			if err := emit(ev); err != nil {
				return err
			}
		}
	}
	return nil
}
