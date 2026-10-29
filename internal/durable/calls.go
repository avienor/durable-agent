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
	unshown []byte // output not yet given to Output; unbounded, unlike buf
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
// outputEvery and given to out after that commit. Only the bounded part of
// it is stored, but out gets all of it, as a terminal would.
//
// When ctx is cancelled or out fails, the run stops: the abort mark is
// committed first, then the calls are stopped, then one commit gives each
// call without a result an aborted result and ends the run. A crash at any
// point in that leaves the mark, and resume finishes the stopping.
func (h *Harness) runTools(ctx context.Context, id ID, r run, a attemptState, out Output) error {
	dir, err := h.workdir(id)
	if err != nil {
		return err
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
				return err
			}
			if err := show(out.Result, res); err != nil {
				return h.abort(r, out, err)
			}
			continue
		}
		jobs = append(jobs, &job{callState: c, tool: t, number: len(c.runs) + 1, buf: tool.NewBuffer(t.Keep)})
	}
	if len(jobs) == 0 {
		return nil
	}

	// The intent of every call, in one commit, before any of them runs.
	if err := h.startToolRuns(r, a.n, jobs); err != nil {
		return err
	}
	for _, j := range jobs {
		if err := show(out.Call, j.call); err != nil {
			return h.abort(r, out, err)
		}
	}
	// A Ctrl-C that came before this point keeps every call from starting.
	// One that comes later reaches the calls through the loop below.
	if err := ctx.Err(); err != nil {
		return h.abort(r, out, err)
	}

	// The calls run under their own context, so that a Ctrl-C reaches them
	// only after the abort mark is committed.
	toolCtx, cancelTools := context.WithCancel(context.WithoutCancel(ctx))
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
	var stopped, storeErr error // why the run stops; a commit that failed
	stop := func(why error) {
		if stopped != nil || storeErr != nil {
			return
		}
		stopped, cancelled = why, nil
		storeErr = h.requestAbort(r) // the mark, before anything stops
		cancelTools()
	}
	fail := func(err error) {
		if storeErr == nil {
			storeErr = err
			cancelTools()
		}
	}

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
			if storeErr != nil || (stopped != nil && errors.Is(ev.err, context.Canceled)) {
				continue // stopped mid-call: finishAbort gives it its result
			}
			// A call that ended on its own keeps its result, even after a stop.
			res := tool.Result(j.call, j.buf.Output(), ev.err)
			if err := h.endToolRun(r, a.n, j, res); err != nil {
				fail(err)
				continue
			}
			j.result, j.dirty = &res, false
			err := showOutput(out, j)
			if err == nil {
				err = show(out.Result, res)
			}
			if err != nil {
				stop(err)
			}
		case <-tick.C:
			if storeErr != nil {
				continue
			}
			if err := h.storeOutputs(r, a.n, jobs); err != nil {
				fail(err)
				continue
			}
			for _, j := range jobs {
				if err := showOutput(out, j); err != nil {
					stop(err)
				}
			}
		case <-cancelled:
			stop(ctx.Err())
		}
	}

	if storeErr != nil {
		// The run stays open, as after a crash: resume settles it.
		return storeErr
	}
	if stopped == nil {
		return nil
	}
	// Keep the output that arrived since the last tick in the aborted results.
	if err := h.storeOutputs(r, a.n, jobs); err != nil {
		return errors.Join(stopped, err)
	}
	return h.abort(r, out, stopped)
}

// abort ends r as stopped for why, after its abort mark: every call without
// a result gets an aborted one, in one commit with the run's end, and out is
// given those results.
func (h *Harness) abort(r run, out Output, why error) error {
	if err := h.requestAbort(r); err != nil {
		return errors.Join(why, err)
	}
	results, err := h.finishAbort(r)
	if err != nil {
		return errors.Join(why, err)
	}
	for _, res := range results {
		show(out.Result, res) // the run has ended; an error here changes nothing
	}
	return fmt.Errorf("answer aborted: %w", why)
}

// show calls f with v if f is set.
func show[T any](f func(T) error, v T) error {
	if f == nil {
		return nil
	}
	return f(v)
}

// showOutput gives out the output of j that arrived before its last commit
// and has not been shown.
func showOutput(out Output, j *job) error {
	if j.dirty || len(j.unshown) == 0 {
		return nil // not committed yet, or nothing new
	}
	text := string(j.unshown)
	j.unshown = j.unshown[:0]
	if out.Output == nil {
		return nil
	}
	return out.Output(j.call.ID, text)
}
