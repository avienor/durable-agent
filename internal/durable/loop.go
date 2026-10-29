package durable

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/avienor/iona/internal/model"
	"github.com/avienor/iona/internal/tool"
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
	retryAt time.Time   // when the next attempt may start; zero if none follows
	calls   []callState // the tool calls in its message, in order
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

// A step is what an unfinished run does next.
type step interface{ isStep() }

type (
	// sendAttempt sends attempt n, which has started, the nth of its turn.
	sendAttempt struct{ n, nth int }
	// retryAttempt waits until at and starts attempt n, the nth of its turn.
	retryAttempt struct {
		n, nth  int
		at      time.Time
		failure string
	}
	// runTools runs the calls of the attempt that have no result.
	runTools struct{ attempt attemptState }
	// startTurn starts attempt n, the first of a new turn.
	startTurn struct{ n int }
	// limitReached ends the run: it has had its turns.
	limitReached struct{ turns int }
	// finishAbort ends a run the user stopped.
	finishAbort struct{}
)

func (sendAttempt) isStep()  {}
func (retryAttempt) isStep() {}
func (runTools) isStep()     {}
func (startTurn) isStep()    {}
func (limitReached) isStep() {}
func (finishAbort) isStep()  {}

// next decides from what is stored what an unfinished run does now. It is
// pure, so Ask and Resume can both loop over it: whatever a crash left, it
// is a state next already knows.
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
		return sendAttempt{n: last.n, nth: nth}, nil
	case !last.retryAt.IsZero():
		return retryAttempt{n: last.n + 1, nth: nth + 1, at: last.retryAt, failure: last.failure}, nil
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

// drive runs r from where it stands until it ends. Every step commits
// before the next one starts.
func (h *Harness) drive(ctx context.Context, id ID, r run, out Output) error {
	// failed is why the last attempt this process sent failed, if it did. A
	// retry reports it as it came, not as the text it was stored as.
	var failed error
	for {
		s, err := h.load(r)
		if err != nil {
			return err
		}
		st, err := next(s)
		if err != nil {
			return err
		}
		switch st := st.(type) {
		case sendAttempt:
			msg, err := h.attempt(ctx, id, r, st.n, st.nth, out)
			at, _ := h.retryAt(st.nth, msg, err)
			ended, serr := h.endAttempt(r, st.n, msg, err, at)
			if serr != nil {
				return errors.Join(err, serr)
			}
			if ended {
				return err // nil for an answer the model finished
			}
			failed = err
		case retryAttempt:
			if failed == nil {
				failed = errors.New(st.failure) // stored by a process before this one
			}
			if err := h.retry(ctx, r, st.n, st.at, failed); err != nil {
				return err
			}
			failed = nil
		case runTools:
			if err := h.runTools(ctx, id, r, st.attempt, out); err != nil {
				return err
			}
		case startTurn:
			if err := h.startAttempt(r, st.n); err != nil {
				return err
			}
		case limitReached:
			failure := fmt.Errorf("stopped after %d turns, the run's limit", st.turns)
			return errors.Join(failure, h.endRun(r, model.StopError, failure.Error()))
		case finishAbort:
			results, err := h.finishAbort(r)
			if err != nil {
				return err
			}
			if out.Result != nil {
				for _, res := range results {
					out.Result(res) // the run has ended; an error here changes nothing
				}
			}
			return fmt.Errorf("answer aborted: %w", context.Canceled)
		default:
			return fmt.Errorf("unknown step %T", st)
		}
	}
}

// retry waits until at, then starts attempt n of r. A cancel during the
// wait ends the run as aborted instead. failure is why the attempt before
// failed.
func (h *Harness) retry(ctx context.Context, r run, n int, at time.Time, failure error) error {
	if err := h.wait(ctx, at); err != nil {
		aborted := fmt.Errorf("answer aborted while waiting to retry: %w (last failure: %w)", err, failure)
		if serr := h.endRun(r, model.StopAborted, ""); serr != nil {
			return errors.Join(aborted, serr)
		}
		return aborted
	}
	return h.startAttempt(r, n)
}

// attempt sends the request for attempt n of r, the nth of its turn, with
// the conversation so far. Each delta is committed before out sees it; if
// the commit fails, the turn stops.
func (h *Harness) attempt(ctx context.Context, id ID, r run, n, nth int, out Output) (model.Message, error) {
	failed := model.Message{Role: model.RoleAssistant, Model: r.model, StopReason: model.StopError}
	history, err := h.history(id, r)
	if err != nil {
		return failed, err
	}
	if out.Begin != nil {
		if err := out.Begin(id, nth); err != nil {
			return failed, err
		}
	}
	seq := 0
	req := model.Request{Model: r.model, Messages: history, Tools: h.specs}
	return h.model.Turn(ctx, req, func(d model.TextDelta) error {
		seq++
		if err := h.appendDelta(r, n, seq, d); err != nil {
			return err
		}
		if out.Text == nil {
			return nil
		}
		return out.Text(d)
	})
}
