package durable

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/avienor/iona/internal/model"
)

// fakeModel answers each Turn with the next scripted reply, keeping
// model.Client's contract: deltas go to onText, and the message comes back
// with what onText was given and a stop reason.
type fakeModel struct {
	replies  []fakeReply
	requests []model.Request
}

type fakeReply struct {
	deltas []model.TextDelta
	opaque []string         // per part, on the returned message
	reason model.StopReason // Stop when empty
	err    error            // returned with a reason other than Stop
	crash  bool             // panic after the deltas, as if the process died
	calls  []model.ToolCall // parts after the text parts
}

// crash runs f, which must crash as a killed process would: f stops without
// returning, and its deferred unlock releases the lock as the kernel would.
// Every commit f made stays; nothing after the crash runs.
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

	msg := model.Message{Role: model.RoleAssistant, Model: req.Model, StopReason: model.Stop}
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
	if r.crash {
		panic("fake model: crash")
	}
	msg.Content = content()
	if r.reason != "" && r.reason != model.Stop {
		msg.StopReason = r.reason
		return msg, r.err
	}
	return msg, nil
}

// open returns a harness over a new database in a temporary directory.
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

// clock is a fake clock: a sleep moves it forward at once and is recorded.
type clock struct {
	t     time.Time
	slept []time.Duration
}

// useClock gives h a fake clock.
func useClock(h *Harness) *clock {
	c := &clock{t: time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)}
	h.now = func() time.Time { return c.t }
	h.sleep = func(ctx context.Context, d time.Duration) error {
		c.slept = append(c.slept, d)
		c.t = c.t.Add(d)
		return nil
	}
	return c
}

// errBroken is what the model returns for a stream that broke.
var errBroken = fmt.Errorf("%w: unexpected EOF", model.ErrBrokenStream)
