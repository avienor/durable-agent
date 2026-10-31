package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/avienor/iona/internal/durable"
	"github.com/avienor/iona/internal/model"
)

// scripted answers each Turn with the next of replies: an answer, or for an
// error the run fails with it.
type scripted struct{ replies []error }

func (s *scripted) Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error) {
	if len(s.replies) == 0 {
		<-ctx.Done() // the first process: nothing answers before it closes
		return model.Message{Role: model.RoleAssistant, StopReason: model.StopError}, ctx.Err()
	}
	err := s.replies[0]
	s.replies = s.replies[1:]
	if err != nil {
		return model.Message{Role: model.RoleAssistant, Model: req.Model, StopReason: model.StopError}, err
	}
	if err := onText(model.TextDelta{Text: "ok"}); err != nil {
		return model.Message{}, err
	}
	return model.Message{Role: model.RoleAssistant, Model: req.Model, StopReason: model.Stop, Content: []model.Part{model.Text{Text: "ok"}}}, nil
}

// When the question of iona ask -c waits on a run that fails, ask says why
// the run failed, not only that the question was not sent.
func TestAskSaysWhyQuestionWasDropped(t *testing.T) {
	dir := t.TempDir()

	// An earlier process leaves a run unfinished with an input waiting on it.
	h, err := durable.Open(dir, &scripted{}, durable.Config{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := h.Open(durable.ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"first", "waits"} {
		if _, err := c.Send(text); err != nil {
			t.Fatal(err)
		}
	}
	id := c.ID()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	h.Close()

	// iona ask -c finishes that run, whose answer starts the next run with
	// the waiting input; the question waits on it, and it fails.
	h, err = durable.Open(dir, &scripted{replies: []error{nil, fmt.Errorf("%w", model.ErrUsageLimit)}}, durable.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	c, err = h.Open(id, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var p printer
	if err := follow(t.Context(), c, &p, durable.InputID{}); err != nil {
		t.Fatalf("follow the resumed run: %v", err)
	}
	in, err := c.Send("question")
	if err != nil {
		t.Fatal(err)
	}
	err = follow(t.Context(), c, &p, in)
	if err == nil || !strings.Contains(err.Error(), model.ErrUsageLimit.Error()) || !strings.Contains(err.Error(), usageURL) {
		t.Errorf("follow = %v, want the usage limit and %s", err, usageURL)
	}
}
