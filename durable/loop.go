package durable

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/avienor/durable-agent/model"
	"github.com/avienor/durable-agent/tool"
)

type runState struct {
	run      run
	maxTurns int
	aborting bool
	attempts []attemptState
}

type attemptState struct {
	n       int
	ended   bool
	reason  model.StopReason
	failure string
	kind    FailureKind
	retryAt time.Time
	usage   model.Usage

	// compaction is the number of the attempt that opened the compaction
	// this attempt asks a summary for, or 0 for an attempt at a turn.
	compaction int
	calls      []callState
}

func (a attemptState) closesTurn() bool {
	return a.ended && a.reason == model.Stop && len(a.calls) > 0
}

func (a attemptState) summary() bool { return a.compaction != 0 }

// placed reports a summary that later requests send.
func (a attemptState) placed() bool {
	return a.summary() && a.ended && a.reason == model.Stop
}

type callState struct {
	part   int
	call   model.ToolCall
	result *model.ToolResultMessage
	runs   []toolRun
}

type toolRun struct {
	number int
	replay tool.Replay
	ended  bool
	ending string
	out    tool.Output
}

func (c callState) lastRun() (toolRun, bool) {
	if len(c.runs) == 0 {
		return toolRun{}, false
	}
	return c.runs[len(c.runs)-1], true
}

// position returns the turn of attempt i and its number among the attempts
// of that turn. A summary is not a turn: its attempts count from the one
// that opened its compaction.
func (s runState) position(i int) (turn, nth int) {
	turn = 1
	for j := range i {
		switch {
		case s.endsTurn(j):
			turn, nth = turn+1, 0
		case !s.attempts[j].summary():
			nth++
		}
	}
	if a := s.attempts[i]; a.summary() {
		return turn, a.n - a.compaction + 1
	}
	return turn, nth + 1
}

// endsTurn reports whether attempt i is the last of its turn. It is when it
// closed a tool round, or when it answered and a compaction opened right
// after it. A turn the model refused as too big goes on after its summary.
func (s runState) endsTurn(i int) bool {
	a := s.attempts[i]
	return a.closesTurn() || !a.summary() && a.ended && a.reason == model.Stop && i+1 < len(s.attempts) && s.attempts[i+1].summary()
}

// recovered reports whether a summary came after the start of the turn of
// attempt i. A turn the model refused as too big gets one.
func (s runState) recovered(i int) bool {
	for j := i - 1; j >= 0 && !s.endsTurn(j); j-- {
		if s.attempts[j].summary() {
			return true
		}
	}
	return false
}

type step interface{ isStep() }

type (
	sendAttempt  struct{ n, turn, nth, compaction int }
	retryAttempt struct {
		n  int
		at time.Time
	}
	runTools     struct{ attempt attemptState }
	startTurn    struct{ n int }
	limitReached struct{ turns int }
	finishAbort  struct{}
)

func (sendAttempt) isStep()  {}
func (retryAttempt) isStep() {}
func (runTools) isStep()     {}
func (startTurn) isStep()    {}
func (limitReached) isStep() {}
func (finishAbort) isStep()  {}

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
		return sendAttempt{n: last.n, turn: turn, nth: nth, compaction: last.compaction}, nil
	case !last.retryAt.IsZero():
		return retryAttempt{n: last.n + 1, at: last.retryAt}, nil
	case last.placed():
		return startTurn{n: last.n + 1}, nil
	case !last.closesTurn():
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

func (h *Harness) drive(ctx context.Context, id ID, r run, f *frontend) (Event, error) {
	// A run the user stopped ends without waiting on the model list.
	window := -1
	lookup := func() int {
		if window < 0 {
			window = h.window(ctx, r.model)
		}
		return window
	}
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
			if st.compaction != 0 {
				if err := h.budgetSummary(r, st.compaction, lookup()); err != nil {
					return nil, err
				}
			}
			msg, err := h.attempt(ctx, id, r, st, f.emit)
			if closed(ctx) {
				return nil, errClosed
			}
			at, _ := h.retryAt(st.nth, msg, err)
			ended, settled, serr := h.endAttempt(r, st.n, msg, err, at, f.choice, lookup())
			if serr != nil {
				return nil, errors.Join(err, serr)
			}
			if qerr := f.queue(settled); qerr != nil {
				return nil, qerr
			}
			if st.compaction != 0 && err == nil {
				if err := f.emit(Compacted{Summary: msg.Text()}); err != nil {
					return nil, err
				}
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
			joined, err := h.startTurn(r, st.n, lookup())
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

// window returns the model's context window, or 0 when it is not known.
func (h *Harness) window(ctx context.Context, slug string) int {
	if h.cfg.ContextWindow == nil {
		return 0
	}
	w, err := h.cfg.ContextWindow(ctx, slug)
	if err != nil {
		return 0
	}
	return max(w, 0)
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

// An attempt at a summary sends no Text events, since the summary is not
// an answer.
func (h *Harness) attempt(ctx context.Context, id ID, r run, st sendAttempt, emit func(Event) error) (model.Message, error) {
	broken := model.Message{Role: model.RoleAssistant, Model: r.model, StopReason: model.StopError}
	var req model.Request
	var started Event
	if st.compaction != 0 {
		var reason CompactionReason
		var err error
		if req, reason, err = h.summaryFor(id, r, st.compaction); err != nil {
			return broken, err
		}
		started = Compacting{Attempt: st.nth, Reason: reason}
	} else {
		history, err := h.history(id, r)
		if err != nil {
			return broken, err
		}
		req = model.Request{Model: r.model, Effort: r.effort, Instructions: h.cfg.Instructions, Messages: history, Tools: h.specs, Now: h.now()}
		started = AttemptStarted{Turn: st.turn, Attempt: st.nth}
	}
	if err := emit(started); err != nil {
		return broken, err
	}
	seq := 0
	msg, err := h.model.Turn(ctx, req, func(d model.TextDelta) error {
		seq++
		if err := h.appendDelta(r, st.n, seq, d); err != nil {
			return err
		}
		if st.compaction != 0 {
			return nil
		}
		return emit(Text{Delta: d, Run: r.ordinal, Turn: st.turn, Attempt: st.nth, Seq: seq})
	})
	perr := checkParts(msg)
	if perr == nil && err == nil && st.compaction != 0 {
		perr = checkSummary(msg)
	}
	if perr != nil {
		msg.StopReason = model.StopError
		return msg, errors.Join(perr, err)
	}
	return msg, err
}

func checkSummary(msg model.Message) error {
	if len(msg.ToolCalls()) > 0 {
		return errors.New("the model called a tool instead of writing the summary")
	}
	if strings.TrimSpace(msg.Text()) == "" {
		return errors.New("the model wrote an empty summary")
	}
	return nil
}

// A *model.ToolCall satisfies model.Part too.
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
