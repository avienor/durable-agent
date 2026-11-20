package telegram

import (
	"sync"

	"github.com/avienor/iona/internal/durable"
)

// live is what the event reader tells the sender: the answer of the run
// going on, so far, and that a run ended. The reader never waits on it,
// so a slow Telegram cannot hold up a run.
type live struct {
	mu      sync.Mutex
	draft   string   // the answer so far of the run going on
	id      int64    // the run's draft_id; each run gets a new one
	version int      // changes with every change of draft
	notices []string // replies to commands, not yet sent
	wake    chan struct{}
}

func newLive() *live {
	return &live{id: 1, wake: make(chan struct{}, 1)}
}

// read returns the draft and its version.
func (l *live) read() (text string, id int64, version int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.draft, l.id, l.version
}

// notice queues a reply to a command. Notices are not recorded, so one a
// crash cuts off is lost.
func (l *live) notice(text string) {
	l.mu.Lock()
	l.notices = append(l.notices, text)
	l.mu.Unlock()
	l.poke()
}

// takeNotices returns the queued notices and forgets them.
func (l *live) takeNotices() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.notices
	l.notices = nil
	return n
}

// change applies f to the draft.
func (l *live) change(f func()) {
	l.mu.Lock()
	f()
	l.version++
	l.mu.Unlock()
	l.poke()
}

// poke wakes the sender.
func (l *live) poke() {
	select {
	case l.wake <- struct{}{}:
	default: // a wake is already waiting
	}
}

// readEvents takes events until they end. A run's end clears the draft
// and wakes the sender, whose outcome it will read from the store.
func (l *live) readEvents(events <-chan durable.Event) {
	for ev := range events {
		switch ev := ev.(type) {
		case durable.AttemptStarted:
			if ev.Attempt > 1 { // a retry writes its answer from the start
				l.change(func() { l.draft = "" })
			}
		case durable.Text:
			l.change(func() { l.draft += ev.Delta.Text })
		case durable.RunAnswered, durable.RunAborted, durable.RunFailed:
			l.newRun()
		}
	}
}

// newRun clears the draft and gives the next run a new draft id.
func (l *live) newRun() {
	l.change(func() { l.draft, l.id = "", l.id+1 })
}
