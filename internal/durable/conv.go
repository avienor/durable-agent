package durable

import (
	"context"
	"errors"
	"sync"
)

var (
	// errClosed is why a conversation's work stops when its frontend closes
	// it. Nothing is committed after it, so the run is left as a crash
	// would leave it.
	errClosed = errors.New("conversation closed")
	// errAborted is why a run's work stops when the user stops the run.
	errAborted = errors.New("aborted by the user")
)

// closed reports whether ctx was cancelled because the conversation was
// closed.
func closed(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errClosed)
}

// Conv is a conversation a frontend has open. While it is open, a goroutine
// of its own runs the conversation's runs and sends what they do on Events.
// The database is all that goroutine shares with Send and Abort, apart from
// which run it is driving.
type Conv struct {
	h       *Harness
	id      ID
	model   string // the slug the runs Send starts ask
	resumed bool
	unlock  func()

	events chan Event
	wake   chan struct{} // room for one signal: Send stored an input
	ctx    context.Context
	cancel context.CancelCauseFunc // with errClosed, by Close
	done   chan struct{}           // closed once the goroutine has stopped
	err    error                   // why it stopped, if not for Close; read after done
	once   sync.Once               // releases the lock

	// admit lets Close wait for the Sends and Aborts in flight, so that
	// none commits after the lock is released.
	admit   sync.RWMutex
	closing bool // set by Close; Send and Abort then fail

	mu      sync.Mutex
	running int64                   // the run the goroutine is driving; 0 between runs
	stopRun context.CancelCauseFunc // cancels running's work
}

// Open opens conversation id for a frontend, or a new conversation for the
// zero ID, which is stored with its first input. The runs Send starts ask
// the model slug, or for an empty slug the model the conversation's last
// run asked. Open takes the conversation's lock, which Close releases, so it
// fails with ErrBusy while another process has the conversation open.
//
// A run that a crash or a Close left unfinished goes on at once. Its
// cut-off attempt counts as failed, and a cut-off tool call runs again only
// if its tool is replay-safe.
func (h *Harness) Open(id ID, slug string) (*Conv, error) {
	if id == (ID{}) {
		if slug == "" {
			return nil, errors.New("a new conversation needs a model")
		}
		id = newID()
	} else if err := exists(h.db, id); err != nil {
		return nil, err // before lock, which would create a lock file
	}
	unlock, err := h.lock(id)
	if err != nil {
		return nil, err
	}
	if slug == "" {
		slug, err = h.lastModel(id)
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

	ctx, cancel := context.WithCancelCause(context.Background())
	c := &Conv{
		h: h, id: id, model: slug, resumed: resumed, unlock: unlock,
		events: make(chan Event), wake: make(chan struct{}, 1),
		ctx: ctx, cancel: cancel, done: make(chan struct{}),
	}
	go c.loop(r)
	return c, nil
}

// ID returns the conversation's ID, which for a new conversation names
// nothing stored until the first Send.
func (c *Conv) ID() ID { return c.id }

// Resumed reports whether Open found an unfinished run, which the
// conversation goes on with before anything else.
func (c *Conv) Resumed() bool { return c.resumed }

// Events returns the channel the conversation's runs report on. It has no
// buffer: a run waits until the frontend takes each event. It is closed once
// the conversation's work has stopped, after Close or after a failure that
// Close then returns.
func (c *Conv) Events() <-chan Event { return c.events }

// Input is what a frontend sends to a conversation: the user's text, and
// optionally a key that names it. A conversation stores an input with a
// given key once, so a frontend that cannot tell whether an earlier Send
// was stored, such as one that crashed before it marked the message as
// handled, can send it again.
type Input struct {
	Text string
	Key  string // empty for an input that needs no key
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
	if in.Text == "" {
		return InputID{}, errors.New("an input needs text")
	}
	c.admit.RLock()
	defer c.admit.RUnlock()
	if c.closing {
		return InputID{}, errClosed
	}
	_, id, err := c.h.accept(c.id, in, c.model)
	if err != nil {
		return InputID{}, err
	}
	select {
	case c.wake <- struct{}{}:
	default: // a signal is already waiting, and the goroutine reads the store when it takes it
	}
	return id, nil
}

// Abort stops the run going on, as Ctrl-C does: the run ends as aborted,
// and its events end with RunAborted. The mark that the user stopped it is
// committed before anything stops, so a crash in between still ends the run
// as aborted, and a run that has not started its work yet ends at its
// start. An answer the model had finished before the mark committed is not
// undone: the run ends as answered, but the inputs waiting on it are
// dropped. With no run going on, Abort does nothing.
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

// loop runs the conversation's runs until it is closed: first the
// unfinished run Open found, if any, then each run an input starts.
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
		// An answer can start the next run itself, with the inputs that
		// waited on it, so the store is read before waiting for a Send.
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

// goOn drives r until it ends, and reports how it ended. A run Open found is
// recovered first. A run an input started reports its inputs as joined.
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

	f := &frontend{emit: c.emit, wake: c.wake, model: c.model}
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

// emit gives ev to the frontend, and waits until it takes it or the
// conversation is closed.
func (c *Conv) emit(ev Event) error {
	select {
	case c.events <- ev:
		return nil
	case <-c.ctx.Done():
		return errClosed
	}
}

// frontend is how a run reaches the frontend that has its conversation open.
type frontend struct {
	emit func(Event) error
	// wake fires when Send has stored an input, so that a run waiting on
	// its tools or its backoff reports the input at once. A signal missed
	// only delays the report to the next step, which reads the store.
	wake   <-chan struct{}
	queued int64  // the last input reported as queued
	model  string // the slug a run the waiting inputs start asks, as Send's runs do
}

// reportQueued gives f an InputQueued for each input waiting on r that it
// has not been given one for.
func (h *Harness) reportQueued(r run, f *frontend) error {
	ins, err := h.inputs(r.id)
	if err != nil {
		return err
	}
	return f.queue(ins)
}

// queue gives f an InputQueued for each waiting input in ins that it has not
// been given one for. A commit that settles inputs returns them as they
// waited, so f hears of one sent after its last read and before that commit.
func (f *frontend) queue(ins []input) error {
	for _, in := range ins {
		if in.state != inputWaiting || in.id <= f.queued {
			continue
		}
		f.queued = in.id
		if err := f.emit(InputQueued{Input: InputID{in.id}, Text: in.text}); err != nil {
			return err
		}
	}
	return nil
}

// reportJoined gives emit an InputJoined for each input of r that joined
// after attempt n, or before the first turn when n is 0.
func (h *Harness) reportJoined(r run, n int, emit func(Event) error) error {
	return h.reportInputs(r, emit, func(in input) Event {
		if in.state != inputJoined || in.after != n {
			return nil
		}
		return InputJoined{Input: InputID{in.id}}
	})
}

// reportDropped gives emit an InputDropped for each input of r, which has
// ended, that was dropped.
func (h *Harness) reportDropped(r run, emit func(Event) error) error {
	return h.reportInputs(r, emit, func(in input) Event {
		if in.state != inputDropped {
			return nil
		}
		return InputDropped{Input: InputID{in.id}}
	})
}

// reportInputs gives emit the event that event returns for each input of r,
// in the order they were sent, skipping those it returns nil for.
func (h *Harness) reportInputs(r run, emit func(Event) error, event func(input) Event) error {
	ins, err := h.inputs(r.id)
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
