package durable

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/avienor/durable-agent/model"
)

func sendOn(t *testing.T, h *Harness, id ID, slug string, effort model.Effort, in Input) ID {
	t.Helper()
	c, err := h.Open(t.Context(), id, slug, effort)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer closeConv(t, c)
	if _, err := c.Send(in); err != nil {
		t.Fatalf("Send: %v", err)
	}
	takeRun(t, c, nil)
	return c.ID()
}

// An empty effort is the last run's while the model stays the same. Another
// model starts with the server's choice, as a new conversation does.
func TestRunsAskWithTheEffort(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Paris.")}},
		{deltas: []model.TextDelta{text(0, "Berlin.")}},
		{deltas: []model.TextDelta{text(0, "Rome.")}},
		{deltas: []model.TextDelta{text(0, "Madrid.")}},
	}}
	h := open(t, m)
	id := sendOn(t, h, ID{}, "gpt-a", "high", Input{Text: "Capital of France?"})
	sendOn(t, h, id, "gpt-b", "", Input{Text: "And Germany?"})
	sendOn(t, h, id, "", "low", Input{Text: "And Italy?"})
	sendOn(t, h, id, "", "", Input{Text: "And Spain?"})

	conv, err := h.Read(id, Window{})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct {
		model  string
		effort model.Effort
	}{{"gpt-a", "high"}, {"gpt-b", ""}, {"gpt-b", "low"}, {"gpt-b", "low"}} {
		if r := m.requests[i]; r.Model != want.model || r.Effort != want.effort {
			t.Errorf("request %d asked %s at %q, want %s at %q", i+1, r.Model, r.Effort, want.model, want.effort)
		}
		if r := conv.Runs[i]; r.Model != want.model || r.Effort != want.effort {
			t.Errorf("run %d stored %s at %q, want %s at %q", i+1, r.Model, r.Effort, want.model, want.effort)
		}
	}
}

// A run goes on with the effort it started with, whatever Open is given.
func TestResumedRunKeepsItsEffort(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa")}, crash: true},
		{deltas: []model.TextDelta{text(0, "Paris.")}},
		{deltas: []model.TextDelta{text(0, "Berlin.")}},
	}}
	h := open(t, m)
	useClock(h)
	id := newID()
	r, _, err := h.accept(id, Input{Text: "Capital of France?"}, choice{model: "gpt-a", effort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	crash(t, func() { h.drive(t.Context(), id, r, quiet()) })

	c, err := h.Open(t.Context(), id, "", "low")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	if !c.Resumed() {
		t.Fatal("Open found no unfinished run")
	}
	takeRun(t, c, nil)
	if _, err := c.Send(Input{Text: "And Germany?"}); err != nil {
		t.Fatal(err)
	}
	takeRun(t, c, nil)

	if got := m.requests[1].Effort; got != "high" {
		t.Errorf("the resumed run asked at %q, want high", got)
	}
	if got := m.requests[2].Effort; got != "low" {
		t.Errorf("the next run asked at %q, want low", got)
	}
}

func TestSummaryAsksWithTheRunsEffort(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "The user asked for capitals.")}}}}
	h, id := twoTurns(t, m)
	sendOn(t, h, id, "", "low", Input{Compact: true})

	if got := m.requests[2]; got.Instructions != summaryInstructions || got.Effort != "low" {
		t.Errorf("third request = %q at %q, want the summary request at low", got.Instructions, got.Effort)
	}
}

func TestOpenRefusesAnEffortTheModelLacks(t *testing.T) {
	levels := map[string][]model.Effort{"gpt-a": {"low", "high"}, "gpt-b": nil}
	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "Paris.")}}}}
	h, err := Open(t.TempDir(), m, Config{Efforts: func(ctx context.Context, slug string) ([]model.Effort, error) {
		l, ok := levels[slug]
		if !ok {
			return nil, fmt.Errorf("no model %q", slug)
		}
		return l, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	var effortErr *EffortError
	if _, err := h.Open(t.Context(), ID{}, "gpt-a", "max"); !errors.As(err, &effortErr) {
		t.Errorf("Open at an effort gpt-a lacks: err = %v, want an *EffortError", err)
	}
	if _, err := h.Open(t.Context(), ID{}, "gpt-gone", "high"); err == nil {
		t.Error("Open of a model with no listed efforts returned no error")
	}
	id := sendOn(t, h, ID{}, "gpt-a", "high", Input{Text: "Capital of France?"})
	if _, err := h.Open(t.Context(), id, "gpt-b", "high"); !errors.As(err, &effortErr) {
		t.Errorf("Open of gpt-b at high: err = %v, want an *EffortError", err)
	}
	c, err := h.Open(t.Context(), id, "", "")
	if err != nil {
		t.Fatalf("Open after refused ones: %v", err)
	}
	closeConv(t, c)
}

// Opening a conversation at the model and effort its last run asked checks
// nothing, so its unfinished run can go on without the model list.
func TestOpenAsBeforeNeedsNoModelList(t *testing.T) {
	var listErr error
	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "Paris.")}}}}
	h, err := Open(t.TempDir(), m, Config{Efforts: func(ctx context.Context, slug string) ([]model.Effort, error) {
		return []model.Effort{"high"}, listErr
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	id := sendOn(t, h, ID{}, "gpt-a", "high", Input{Text: "Capital of France?"})

	listErr = errors.New("signed out")
	for _, open := range []struct {
		slug   string
		effort model.Effort
	}{{"", ""}, {"gpt-a", "high"}} {
		c, err := h.Open(t.Context(), id, open.slug, open.effort)
		if err != nil {
			t.Fatalf("Open(%q, %q) without the model list: %v", open.slug, open.effort, err)
		}
		closeConv(t, c)
	}
}

func TestOpenStopsCheckingTheEffortWhenCancelled(t *testing.T) {
	h, err := Open(t.TempDir(), &fakeModel{}, Config{Efforts: func(ctx context.Context, slug string) ([]model.Effort, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := h.Open(ctx, ID{}, "gpt-a", "high"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Open with a list that never comes: err = %v, want the context's", err)
	}
}
