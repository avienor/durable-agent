package durable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/avienor/durable-agent/tool"
)

const outputEvery = 100 * time.Millisecond

type job struct {
	callState
	tool    tool.Tool
	number  int
	buf     *tool.Buffer
	dirty   bool
	unshown []byte
}

type event struct {
	job  int
	text []byte
	end  bool
	err  error
}

type eventWriter struct {
	job    int
	events chan<- event
}

func (w eventWriter) Write(p []byte) (int, error) {
	// The tool may reuse p as soon as Write returns.
	w.events <- event{job: w.job, text: append([]byte(nil), p...)}
	return len(p), nil
}

func (h *Harness) runTools(ctx context.Context, id ID, r run, a attemptState, f *frontend) (Event, error) {
	emit := f.emit
	dir, err := workdir(h.db, id)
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

	if err := h.startToolRuns(r, a.n, jobs); err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if err := emit(CallStarted{Call: j.call, Execution: j.number}); err != nil {
			return nil, err
		}
	}
	if ctx.Err() != nil {
		if closed(ctx) {
			return nil, errClosed
		}
		return h.abort(r, f)
	}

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
	var stopped, storeErr error
	stop := func(why error) {
		if stopped != nil || storeErr != nil {
			return
		}
		stopped, cancelled = why, nil
		if !errors.Is(why, errClosed) {
			storeErr = h.requestAbort(r)
		}
		cancelTools()
	}
	fail := func(err error) {
		if storeErr == nil {
			storeErr = err
			cancelTools()
		}
	}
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
				stop(context.Cause(ctx))
			}
			if frozen() || (stopped != nil && errors.Is(ev.err, context.Canceled)) {
				continue
			}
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
		return nil, storeErr
	case stopped == nil:
		return nil, nil
	case errors.Is(stopped, errClosed):
		return nil, errClosed
	}
	if err := h.storeOutputs(r, a.n, jobs); err != nil {
		return nil, err
	}
	return h.abort(r, f)
}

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

func showOutput(emit func(Event) error, j *job) error {
	if j.dirty || len(j.unshown) == 0 {
		return nil
	}
	text := string(j.unshown)
	j.unshown = j.unshown[:0]
	return emit(CallOutput{CallID: j.call.ID, Text: text})
}
