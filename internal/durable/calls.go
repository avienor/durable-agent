package durable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/avienor/iona/internal/tool"
)

// outputEvery is how often a running call's output is committed: pi's
// default. A crash loses at most about this much of it.
const outputEvery = 100 * time.Millisecond

// job is one call that runs in this process.
type job struct {
	callState
	tool    tool.Tool
	number  int // of its run: 1, or more after a crash
	buf     *tool.Buffer
	dirty   bool   // buf holds output not yet committed
	unshown []byte // output not yet given to emit; unbounded, unlike buf
}

// event is what a call's goroutine sends: output it wrote, or its end.
type event struct {
	job  int
	text []byte
	end  bool
	err  error
}

// eventWriter is the out a tool writes to. It never touches the database:
// the goroutine that runs the run commits what it receives.
type eventWriter struct {
	job    int
	events chan<- event
}

func (w eventWriter) Write(p []byte) (int, error) {
	// The tool may reuse p as soon as Write returns.
	w.events <- event{job: w.job, text: append([]byte(nil), p...)}
	return len(p), nil
}

// runTools runs the calls of attempt a that have no result, in parallel,
// and returns when each has one. Only this goroutine commits: the calls'
// goroutines send it their output and their end. Output is committed every
// outputEvery and given to emit after that commit. Only the bounded part of
// it is stored, but emit gets all of it, as a terminal would.
//
// When the user aborts the run, the abort mark is committed first, then the
// calls are stopped, then one commit gives each call without a result an
// aborted result and ends the run. A crash at any point in that leaves the
// mark, and the next Open finishes the stopping. When the conversation is
// closed, the calls are stopped and nothing more is committed, so the next
// Open finds them cut off, as after a crash.
func (h *Harness) runTools(ctx context.Context, id ID, r run, a attemptState, f *frontend) (Event, error) {
	emit := f.emit
	dir, err := h.workdir(id)
	if err != nil {
		return nil, err
	}
	var jobs []*job
	for _, c := range a.calls {
		if c.result != nil {
			continue
		}
		t, ok := h.tools[c.call.Name]
		if !ok {
			// No intent: nothing runs.
			res := tool.Result(c.call, tool.Output{}, fmt.Errorf("no tool is named %q", c.call.Name))
			if err := h.storeResult(r, a.n, c.part, res); err != nil {
				return nil, err
			}
			if err := emit(CallEnded{Result: res}); err != nil {
				return nil, err
			}
			continue
		}
		jobs = append(jobs, &job{callState: c, tool: t, number: len(c.runs) + 1, buf: tool.NewBuffer(t.Keep)})
	}
	if len(jobs) == 0 {
		return nil, nil
	}

	// The intent of every call, in one commit, before any of them runs.
	if err := h.startToolRuns(r, a.n, jobs); err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if err := emit(CallStarted{Call: j.call, Execution: j.number}); err != nil {
			return nil, err
		}
	}
	// An abort that came before this point keeps every call from starting.
	// One that comes later reaches the calls through the loop below.
	if ctx.Err() != nil {
		if closed(ctx) {
			return nil, errClosed
		}
		return h.abort(r, f)
	}

	// The calls stop as soon as ctx is cancelled, even while this goroutine
	// waits for the frontend to take an event. Abort cancels ctx only after
	// the abort mark is committed, and Close commits nothing.
	toolCtx, cancelTools := context.WithCancel(ctx)
	defer cancelTools()
	events := make(chan event)
	env := tool.Env{Dir: dir}
	for i, j := range jobs {
		go func() {
			err := j.tool.Run(toolCtx, env, json.RawMessage(j.call.Arguments), eventWriter{job: i, events: events})
			events <- event{job: i, end: true, err: err}
		}()
	}

	tick := time.NewTicker(outputEvery)
	defer tick.Stop()
	cancelled := ctx.Done()
	var stopped, storeErr error // why the calls were stopped; a read or commit that failed
	stop := func(why error) {
		if stopped != nil || storeErr != nil {
			return
		}
		stopped, cancelled = why, nil
		if !errors.Is(why, errClosed) {
			storeErr = h.requestAbort(r) // the mark, before anything stops
		}
		cancelTools()
	}
	fail := func(err error) {
		if storeErr == nil {
			storeErr = err
			cancelTools()
		}
	}
	// After a Close or a failed commit, nothing more is committed.
	frozen := func() bool { return storeErr != nil || errors.Is(stopped, errClosed) }

	for running := len(jobs); running > 0; {
		select {
		case ev := <-events:
			j := jobs[ev.job]
			if !ev.end {
				j.buf.Write(ev.text)
				j.unshown = append(j.unshown, ev.text...)
				j.dirty = true
				continue
			}
			running--
			if stopped == nil && ctx.Err() != nil {
				stop(context.Cause(ctx)) // the call may have ended because of it
			}
			if frozen() || (stopped != nil && errors.Is(ev.err, context.Canceled)) {
				continue // stopped mid-call: finishAbort or the next Open decides on it
			}
			// A call that ended on its own keeps its result, even after an abort.
			res := tool.Result(j.call, j.buf.Output(), ev.err)
			if err := h.endToolRun(r, a.n, j, res); err != nil {
				fail(err)
				continue
			}
			j.result, j.dirty = &res, false
			err := showOutput(emit, j)
			if err == nil {
				err = emit(CallEnded{Result: res})
			}
			if err != nil {
				stop(err)
			}
		case <-tick.C:
			if frozen() {
				continue
			}
			if err := h.storeOutputs(r, a.n, jobs); err != nil {
				fail(err)
				continue
			}
			for _, j := range jobs {
				if err := showOutput(emit, j); err != nil {
					stop(err)
				}
			}
		case <-f.wake:
			if frozen() {
				continue
			}
			if err := h.reportQueued(r, f); err != nil {
				fail(err)
			}
		case <-cancelled:
			stop(context.Cause(ctx))
		}
	}

	switch {
	case storeErr != nil:
		return nil, storeErr // the run stays open, as after a crash: the next Open settles it
	case stopped == nil:
		return nil, nil
	case errors.Is(stopped, errClosed):
		return nil, errClosed
	}
	// Keep the output that arrived since the last tick in the aborted results.
	if err := h.storeOutputs(r, a.n, jobs); err != nil {
		return nil, err
	}
	return h.abort(r, f)
}

// abort ends r as stopped by the user, after its abort mark: every call
// without a result gets an aborted one, in one commit with the run's end,
// and f is given the inputs that waited on r and those results.
func (h *Harness) abort(r run, f *frontend) (Event, error) {
	if err := h.requestAbort(r); err != nil {
		return nil, err
	}
	results, settled, err := h.finishAbort(r)
	if err != nil {
		return nil, err
	}
	if err := f.queue(settled); err != nil {
		return nil, err
	}
	for _, res := range results {
		if err := f.emit(CallEnded{Result: res}); err != nil {
			return nil, err
		}
	}
	return RunAborted{}, nil
}

// showOutput gives emit the output of j that arrived before its last commit
// and has not been shown.
func showOutput(emit func(Event) error, j *job) error {
	if j.dirty || len(j.unshown) == 0 {
		return nil // not committed yet, or nothing new
	}
	text := string(j.unshown)
	j.unshown = j.unshown[:0]
	return emit(CallOutput{CallID: j.call.ID, Text: text})
}
