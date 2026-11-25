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
	earlier string   // the text of the run's turns before this one, as outcome joins them
	turn    string   // the text of this turn's attempt so far
	id      int64    // the run's draft_id; each run gets a new one
	version int      // changes with every change of the draft
	ends    int      // runs ended, and conversations replaced, so far
	notices []string // replies to commands, not yet sent
	wake    chan struct{}
}

func newLive() *live {
	return &live{id: 1, wake: make(chan struct{}, 1)}
}

// read returns the draft, the answer so far of the run going on, and its
// version.
func (l *live) read() (text string, id int64, version int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return addTurn(l.earlier, l.turn), l.id, l.version
}

// notice queues a reply to a command. Notices are not recorded (ADR-0011).
func (l *live) notice(text string) {
	l.mu.Lock()
	l.notices = append(l.notices, text)
	l.mu.Unlock()
	l.poke()
}

// nextNotice returns the oldest notice not yet sent. Only the sender takes
// notices off, so it stays the oldest until the sender drops it.
func (l *live) nextNotice() (text string, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.notices) == 0 {
		return "", false
	}
	return l.notices[0], true
}

func (l *live) dropNotice() {
	l.mu.Lock()
	l.notices = l.notices[1:]
	l.mu.Unlock()
}

// change applies f to the draft.
func (l *live) change(f func()) {
	l.mu.Lock()
	f()
	l.version++
	l.mu.Unlock()
	l.poke()
}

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
			l.change(func() {
				if ev.Attempt == 1 { // a new turn; a retry writes its turn's text from the start
					l.earlier = addTurn(l.earlier, l.turn)
				}
				l.turn = ""
			})
		case durable.Text:
			l.change(func() { l.turn += ev.Delta.Text })
		case durable.RunAnswered, durable.RunAborted, durable.RunFailed:
			l.newRun()
		}
	}
}

// newRun clears the draft and gives the next run a new draft id. It also
// tells the sender there may be an outcome to deliver.
func (l *live) newRun() {
	l.change(func() { l.earlier, l.turn, l.id, l.ends = "", "", l.id+1, l.ends+1 })
}

// ended returns how many times newRun was called.
func (l *live) ended() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ends
}
