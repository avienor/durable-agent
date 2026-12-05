package durable

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/avienor/durable-agent/model"
)

type fakeModel struct {
	replies  []fakeReply
	requests []model.Request
}

type fakeReply struct {
	deltas []model.TextDelta
	opaque []string
	reason model.StopReason
	err    error
	crash  bool
	hang   bool
	calls  []model.ToolCall
	usage  model.Usage
	// then runs after the deltas, before the reply ends.
	then func()
}

func crash(t *testing.T, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("did not crash")
		}
	}()
	f()
}

func (f *fakeModel) Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error) {
	f.requests = append(f.requests, req)
	if len(f.replies) == 0 {
		return model.Message{}, fmt.Errorf("fake model: no reply left for request %d", len(f.requests))
	}
	r := f.replies[0]
	f.replies = f.replies[1:]

	msg := model.Message{Role: model.RoleAssistant, Model: req.Model, StopReason: model.Stop, Usage: r.usage}
	var texts []string
	content := func() []model.Part {
		var parts []model.Part
		for i, s := range texts {
			t := model.Text{Text: s}
			if i < len(r.opaque) {
				t.Opaque = r.opaque[i]
			}
			parts = append(parts, t)
		}
		for _, c := range r.calls {
			parts = append(parts, c)
		}
		return parts
	}
	for _, d := range r.deltas {
		for len(texts) <= d.Part {
			texts = append(texts, "")
		}
		texts[d.Part] += d.Text
		if err := onText(d); err != nil {
			msg.StopReason, msg.Content = model.StopError, content()
			return msg, fmt.Errorf("deliver text: %w", err)
		}
	}
	if r.then != nil {
		r.then()
	}
	if r.crash {
		panic("fake model: crash")
	}
	if r.hang {
		<-ctx.Done()
		msg.StopReason, msg.Content = model.StopAborted, content()
		return msg, context.Cause(ctx)
	}
	msg.Content = content()
	if r.reason != "" && r.reason != model.Stop {
		msg.StopReason = r.reason
		return msg, r.err
	}
	return msg, nil
}

func open(t *testing.T, m Model) *Harness {
	t.Helper()
	h, err := Open(t.TempDir(), m, Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

func text(part int, s string) model.TextDelta { return model.TextDelta{Part: part, Text: s} }

func withoutSent[M model.HistoryMessage](msgs []M) []M {
	out := make([]M, len(msgs))
	for i, m := range msgs {
		if msg, ok := any(m).(model.Message); ok {
			msg.Sent = time.Time{}
			m = any(msg).(M)
		}
		out[i] = m
	}
	return out
}

func texts(ins []Input) []string {
	var out []string
	for _, in := range ins {
		out = append(out, in.Text)
	}
	return out
}

func withoutPlaces(evs []Event) []Event {
	out := make([]Event, len(evs))
	for i, ev := range evs {
		if tx, ok := ev.(Text); ok {
			ev = Text{Delta: tx.Delta}
		}
		out[i] = ev
	}
	return out
}

type clock struct {
	t     time.Time
	slept []time.Duration
}

func useClock(h *Harness) *clock {
	c := &clock{t: time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)}
	h.now = func() time.Time { return c.t }
	h.sleep = func(_ context.Context, d time.Duration, _ <-chan struct{}) (bool, error) {
		c.slept = append(c.slept, d)
		c.t = c.t.Add(d)
		return false, nil
	}
	return c
}

var errBroken = fmt.Errorf("%w: unexpected EOF", model.ErrBrokenStream)

func takeRun(t *testing.T, c *Conv, on func(Event)) []Event {
	t.Helper()
	var evs []Event
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-c.Events():
			if !ok {
				t.Fatalf("events ended before the run did, with %v; events: %+v", c.Close(), evs)
			}
			evs = append(evs, ev)
			if on != nil {
				on(ev)
			}
			switch ev.(type) {
			case RunAnswered, RunFailed, RunAborted:
				return evs
			}
		case <-timeout:
			t.Fatalf("the run did not end in 10s; events: %+v", evs)
		}
	}
}

func ask(t *testing.T, h *Harness, id ID, slug, text string) (ID, []Event) {
	t.Helper()
	c, err := h.Open(t.Context(), id, slug, "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer closeConv(t, c)
	if _, err := c.Send(Input{Text: text}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	return c.ID(), takeRun(t, c, nil)
}

func resume(t *testing.T, h *Harness, id ID) []Event {
	t.Helper()
	c, err := h.Open(t.Context(), id, "", "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer closeConv(t, c)
	if !c.Resumed() {
		t.Fatal("Open found no unfinished run")
	}
	return takeRun(t, c, nil)
}

func closeConv(t *testing.T, c *Conv) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func end(evs []Event) Event {
	if len(evs) == 0 {
		return nil
	}
	return evs[len(evs)-1]
}

func crashRun(t *testing.T, h *Harness, text string) ID {
	t.Helper()
	id := newID()
	r, _, err := h.accept(id, Input{Text: text}, choice{model: "gpt-a"})
	if err != nil {
		t.Fatal(err)
	}
	crash(t, func() { h.drive(t.Context(), id, r, quiet()) })
	return id
}

func crashResume(t *testing.T, h *Harness, id ID) {
	t.Helper()
	r, found, err := h.openRun(id)
	if err != nil || !found {
		t.Fatalf("openRun = %v, %v; want the unfinished run", found, err)
	}
	crash(t, func() {
		if end, err := h.recover(r, quiet()); end == nil && err == nil {
			h.drive(t.Context(), id, r, quiet())
		}
	})
}

func quiet() *frontend {
	return &frontend{emit: func(Event) error { return nil }}
}

func aborted(t *testing.T) context.Context {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errAborted)
	return ctx
}
