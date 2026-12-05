package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/avienor/durable-agent/chatgpt"
	"github.com/avienor/durable-agent/durable"
	"github.com/avienor/durable-agent/model"
)

type scripted struct{ replies []error }

func (s *scripted) Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error) {
	if len(s.replies) == 0 {
		<-ctx.Done()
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

func cutOff(t *testing.T, replies ...error) (*durable.Harness, *durable.Conv) {
	t.Helper()
	dir := t.TempDir()
	h, err := durable.Open(dir, &scripted{}, durable.Config{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := h.Open(t.Context(), durable.ID{}, "gpt-a", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"first", "waits"} {
		if _, err := c.Send(durable.Input{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	id := c.ID()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	h.Close()

	h, err = durable.Open(dir, &scripted{replies: replies}, durable.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	c, err = h.Open(t.Context(), id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return h, c
}

func firstInputs(t *testing.T, h *durable.Harness, id durable.ID) ([]string, bool) {
	t.Helper()
	conv, err := h.Read(id, durable.Window{})
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, r := range conv.Runs {
		texts = append(texts, r.Turns[0].Inputs[0].Text)
	}
	return texts, conv.Runs[len(conv.Runs)-1].StopReason != ""
}

func TestResumeFinishesTheRunAnInputStarts(t *testing.T) {
	h, c := cutOff(t, nil, nil)
	var p printer
	if err := finish(t.Context(), h, c, &p); err != nil {
		t.Fatalf("finish: %v", err)
	}
	got, ended := firstInputs(t, h, c.ID())
	if want := []string{"first", "waits"}; !slices.Equal(got, want) || !ended {
		t.Errorf("runs start with %q, last ended: %v; want %q, ended", got, ended, want)
	}
}

func TestAskQuestionGetsItsOwnRun(t *testing.T) {
	h, c := cutOff(t, nil, nil, nil)
	if err := askIn(t.Context(), h, c, "question"); err != nil {
		t.Fatalf("askIn: %v", err)
	}
	got, ended := firstInputs(t, h, c.ID())
	if want := []string{"first", "waits", "question"}; !slices.Equal(got, want) || !ended {
		t.Errorf("runs start with %q, last ended: %v; want %q, ended", got, ended, want)
	}
}

func TestAskSaysQuestionWasNotSent(t *testing.T) {
	h, c := cutOff(t, nil, fmt.Errorf("%w", model.ErrUsageLimit))
	err := askIn(t.Context(), h, c, "question")
	if err == nil || !strings.Contains(err.Error(), "question not sent") ||
		!strings.Contains(err.Error(), model.ErrUsageLimit.Error()) || !strings.Contains(err.Error(), chatgpt.UsageURL) {
		t.Errorf("askIn = %v, want that the question was not sent, the usage limit and %s", err, chatgpt.UsageURL)
	}
	got, _ := firstInputs(t, h, c.ID())
	if want := []string{"first", "waits"}; !slices.Equal(got, want) {
		t.Errorf("runs start with %q, want %q: the question must not be stored", got, want)
	}
}

// A run that compacts or did not finish has no answer to name its effort.
func TestShowNamesTheEffortOfEveryRun(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DURABLE_AGENT_HOME", dir)
	h, err := durable.Open(dir, &scripted{replies: []error{nil, nil, nil}}, durable.Config{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := h.Open(t.Context(), durable.ID{}, "gpt-a", "low")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"first", "second"} {
		if err := askIn(t.Context(), h, c, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Send(durable.Input{Compact: true}); err != nil {
		t.Fatal(err)
	}
	if err := follow(t.Context(), c, new(printer)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(durable.Input{Text: "waits"}); err != nil { // no reply is left, so its run stays unfinished
		t.Fatal(err)
	}
	c.Close()
	h.Close()

	out := stdout(t, func() error { return show(c.ID().String()) })
	for _, want := range []string{
		"assistant (gpt-a, low effort, stop): ok\n",
		"summary (gpt-a, low effort):\n  ok\n",
		"assistant (gpt-a, low effort): unfinished;",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("show printed\n%s\nwant it to hold %q", out, want)
		}
	}
}

func stdout(t *testing.T, f func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdout
	os.Stdout = w
	ferr := f()
	os.Stdout = saved
	w.Close()
	out, err := io.ReadAll(r)
	if err != nil || ferr != nil {
		t.Fatalf("output %q, %v; run: %v", out, err, ferr)
	}
	return string(out)
}

func TestReadLinesReportsReadFailure(t *testing.T) {
	broken := errors.New("input broke")
	for _, tt := range []struct {
		name string
		r    io.Reader
		want error
	}{
		{"end", strings.NewReader("one\ntwo"), nil},
		{"failure", io.MultiReader(strings.NewReader("one\ntwo"), iotest.ErrReader(broken)), broken},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lines, ended := readLines(tt.r)
			var got []string
			for line := range lines {
				got = append(got, line)
			}
			if want := []string{"one", "two"}; !slices.Equal(got, want) {
				t.Errorf("lines = %q, want %q", got, want)
			}
			if err := <-ended; !errors.Is(err, tt.want) {
				t.Errorf("ended with %v, want %v", err, tt.want)
			}
		})
	}
}
