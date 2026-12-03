package durable

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/avienor/iona/model"
	"github.com/avienor/iona/tool"
)

// runState is an unfinished run as stored. The loop reads it again after
// every step, so there is no state in memory that a crash could lose.
type runState struct {
	run      run
	maxTurns int  // 0: no limit
	aborting bool // the user stopped the run; settling it is all that is left
	attempts []attemptState
}

type attemptState struct {
	n       int
	ended   bool
	reason  model.StopReason // empty while open
	failure string
	kind    FailureKind
	retryAt time.Time // when the next attempt may start; zero if none follows
	calls   []callState
}

// closesTurn reports whether a turn ends with this attempt and the next
// attempt starts a new one. Turns are not stored; this is what they are.
func (a attemptState) closesTurn() bool {
	return a.ended && a.reason == model.Stop && len(a.calls) > 0
}

type callState struct {
	part   int // in the message's Content
	call   model.ToolCall
	result *model.ToolResultMessage // nil while it has none
	runs   []toolRun                // each time it started, in order
}

// toolRun is one time a call started: its intent, and its output so far.
type toolRun struct {
	number int
	replay tool.Replay // as the tool declared it when this run started
	ended  bool
	ending string // returned, crashed or aborted
	out    tool.Output
}

func (c callState) lastRun() (toolRun, bool) {
	if len(c.runs) == 0 {
		return toolRun{}, false
	}
	return c.runs[len(c.runs)-1], true
}

// position returns the turn of attempts[i], counting from 1, and the place
// of the attempt in its turn.
func (s runState) position(i int) (turn, nth int) {
	turn, first := 1, 0
	for j := range i {
		if s.attempts[j].closesTurn() {
			turn, first = turn+1, j+1
		}
	}
	return turn, i - first + 1
}

type step interface{ isStep() }

type (
	// sendAttempt sends attempt n, which has started, the nth of its turn.
	sendAttempt struct{ n, turn, nth int }
	// retryAttempt waits until at and starts attempt n.
	retryAttempt struct {
		n  int
		at time.Time
	}
	runTools struct{ attempt attemptState }
	// startTurn starts attempt n, the first of a new turn.
	startTurn struct{ n int }
	// limitReached ends the run: it has had its turns.
	limitReached struct{ turns int }
	finishAbort  struct{}
)

func (sendAttempt) isStep()  {}
func (retryAttempt) isStep() {}
func (runTools) isStep()     {}
func (startTurn) isStep()    {}
func (limitReached) isStep() {}
func (finishAbort) isStep()  {}

// next decides from what is stored what an unfinished run does now. It is
// pure, so a new run and a resumed one loop over it alike: whatever a crash
// left, it is a state next already knows.
func next(s runState) (step, error) {
	if s.aborting {
		return finishAbort{}, nil
	}
	if len(s.attempts) == 0 {
		return nil, fmt.Errorf("run %d has no attempt", s.run.ordinal)
	}
	i := len(s.attempts) - 1
	last := s.attempts[i]
	turn, nth := s.position(i)
	switch {
	case !last.ended:
		return sendAttempt{n: last.n, turn: turn, nth: nth}, nil
	case !last.retryAt.IsZero():
		return retryAttempt{n: last.n + 1, at: last.retryAt}, nil
	case !last.closesTurn():
		// endAttempt ends the run in the same commit as such an attempt.
		return nil, fmt.Errorf("run %d is open, but its last attempt ended it", s.run.ordinal)
	}
	for _, c := range last.calls {
		if c.result == nil {
			return runTools{attempt: last}, nil
		}
	}
	if s.maxTurns > 0 && turn >= s.maxTurns {
		return limitReached{turns: turn}, nil
	}
	return startTurn{n: last.n + 1}, nil
}

// drive runs r from where it stands until it ends, and returns the event
// that reports how it ended. It returns an error instead when it cannot go
// on: the conversation was closed, which leaves r as a crash would, or a
// commit failed. Every step commits before the next one starts, and every
// event is given to f after the commit that holds it.
func (h *Harness) drive(ctx context.Context, id ID, r run, f *frontend) (Event, error) {
	for {
		if closed(ctx) {
			return nil, errClosed
		}
		if err := h.reportQueued(r, f); err != nil {
			return nil, err
		}
		s, err := load(h.db, r)
		if err != nil {
			return nil, err
		}
		st, err := next(s)
		if err != nil {
			return nil, err
		}
		switch st := st.(type) {
		case sendAttempt:
			msg, err := h.attempt(ctx, id, r, st, f.emit)
			if closed(ctx) {
				return nil, errClosed // the attempt stays open, and the next Open fails it as interrupted
			}
			at, _ := h.retryAt(st.nth, msg, err)
			ended, settled, serr := h.endAttempt(r, st.n, msg, err, at, f.model)
			if serr != nil {
				return nil, errors.Join(err, serr)
			}
			if qerr := f.queue(settled); qerr != nil {
				return nil, qerr
			}
			if ended {
				return ending(msg, err), nil
			}
		case retryAttempt:
			if end, err := h.retry(ctx, r, st.n, st.at, f); end != nil || err != nil {
				return end, err
			}
		case runTools:
			if end, err := h.runTools(ctx, id, r, st.attempt, f); end != nil || err != nil {
				return end, err
			}
		case startTurn:
			joined, err := h.startTurn(r, st.n)
			if err != nil {
				return nil, err
			}
			if err := f.queue(joined); err != nil {
				return nil, err
			}
			if err := h.reportJoined(r, st.n-1, f.emit); err != nil {
				return nil, err
			}
		case limitReached:
			failure := fmt.Errorf("stopped after %d turns, the run's limit", st.turns)
			settled, err := h.endRun(r, model.StopError, failure.Error())
			if err != nil {
				return nil, err
			}
			if err := f.queue(settled); err != nil {
				return nil, err
			}
			return failed(failure), nil
		case finishAbort:
			return h.abort(r, f)
		default:
			return nil, fmt.Errorf("unknown step %T", st)
		}
	}
}

func ending(msg model.Message, err error) Event {
	switch {
	case err == nil:
		return RunAnswered{}
	case msg.StopReason == model.StopAborted:
		return RunAborted{}
	default:
		return failed(err)
	}
}

// retry waits until at, then starts attempt n of r. An input sent during the
// wait is reported at once. An abort during the wait ends the run as aborted
// instead.
func (h *Harness) retry(ctx context.Context, r run, n int, at time.Time, f *frontend) (Event, error) {
	for {
		woke, err := h.sleep(ctx, at.Sub(h.now()), f.wake)
		switch {
		case woke:
			if err := h.reportQueued(r, f); err != nil {
				return nil, err
			}
		case closed(ctx):
			return nil, errClosed
		case err != nil:
			settled, err := h.endRun(r, model.StopAborted, "")
			if err != nil {
				return nil, err
			}
			if err := f.queue(settled); err != nil {
				return nil, err
			}
			return RunAborted{}, nil
		default:
			return nil, h.startAttempt(r, n)
		}
	}
}

// attempt sends the request for attempt st of r with the conversation so
// far. Each delta is committed before emit is given it; if the commit fails,
// the turn stops.
func (h *Harness) attempt(ctx context.Context, id ID, r run, st sendAttempt, emit func(Event) error) (model.Message, error) {
	broken := model.Message{Role: model.RoleAssistant, Model: r.model, StopReason: model.StopError}
	history, err := h.history(id, r)
	if err != nil {
		return broken, err
	}
	if err := emit(AttemptStarted{Turn: st.turn, Attempt: st.nth}); err != nil {
		return broken, err
	}
	seq := 0
	req := model.Request{Model: r.model, Instructions: h.cfg.Instructions, Messages: history, Tools: h.specs, Now: h.now()}
	msg, err := h.model.Turn(ctx, req, func(d model.TextDelta) error {
		seq++
		if err := h.appendDelta(r, st.n, seq, d); err != nil {
			return err
		}
		return emit(Text{Delta: d, Run: r.ordinal, Turn: st.turn, Attempt: st.nth, Seq: seq})
	})
	if perr := checkParts(msg); perr != nil {
		msg.StopReason = model.StopError
		return msg, errors.Join(perr, err)
	}
	return msg, err
}

// checkParts reports a part of msg that the harness cannot store. A
// *model.ToolCall satisfies model.Part too, and without this check the run
// would end as answered without running the call.
func checkParts(msg model.Message) error {
	for i, p := range msg.Content {
		switch p.(type) {
		case model.Text, model.ToolCall:
		default:
			return fmt.Errorf("the model returned part %d as %T; a part is a model.Text or model.ToolCall value", i, p)
		}
	}
	return nil
}
