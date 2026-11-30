package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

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

// cutOff leaves a new conversation as a killed iona chat would: a run
// unfinished with an input waiting on it. It opens the conversation again
// with a model that gives replies.
func cutOff(t *testing.T, replies ...error) (*durable.Harness, *durable.Conv) {
	t.Helper()
	dir := t.TempDir()
	h, err := durable.Open(dir, &scripted{}, durable.Config{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := h.Open(durable.ID{}, "gpt-a")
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
	c, err = h.Open(id, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return h, c
}

// firstInputs returns the input each stored run started with, and whether
// its last run has ended.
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

// iona resume goes on until no run does, so the run that a waiting input
// starts when the cut-off run answers is answered too.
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

// iona ask -c finishes the runs already in the conversation, so the question
// always starts a run of its own.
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

// When a run before the question ends without an answer, iona ask -c does not
// send the question, says so, and says why the run ended.
func TestAskSaysQuestionWasNotSent(t *testing.T) {
	h, c := cutOff(t, nil, fmt.Errorf("%w", model.ErrUsageLimit))
	err := askIn(t.Context(), h, c, "question")
	if err == nil || !strings.Contains(err.Error(), "question not sent") ||
		!strings.Contains(err.Error(), model.ErrUsageLimit.Error()) || !strings.Contains(err.Error(), model.UsageURL) {
		t.Errorf("askIn = %v, want that the question was not sent, the usage limit and %s", err, model.UsageURL)
	}
	got, _ := firstInputs(t, h, c.ID())
	if want := []string{"first", "waits"}; !slices.Equal(got, want) {
		t.Errorf("runs start with %q, want %q: the question must not be stored", got, want)
	}
}

// readLines gives every line it read, then says why the input ended: nil at
// its end, and the error when reading failed, so iona chat does not take a
// broken input for Ctrl-D.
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

// A second iona serve that finds the address taken leaves current naming
// the conversation the first one serves, even one with no input stored yet.
func TestServeOnTakenAddressLeavesCurrent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("IONA_HOME", dir)
	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	current := filepath.Join(dir, "current")
	const want = "6faf368f84a63b803c801ea1def888fb\n"
	if err := os.WriteFile(current, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := serve(context.Background(), []string{"-addr", first.Addr().String()}); err == nil {
		t.Fatal("serve on a taken address succeeded")
	}
	got, err := os.ReadFile(current)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("current = %q, want %q", got, want)
	}
}

// A second iona serve on another address leaves current naming the
// conversation the first one serves, even one with no input stored yet.
func TestSecondServeLeavesCurrent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("IONA_HOME", dir)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, []string{"-addr", "127.0.0.1:0"}) }()
	current := filepath.Join(dir, "current")
	var want []byte
	for want == nil {
		select {
		case err := <-served:
			t.Fatalf("the first serve returned before it wrote current: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
		want, _ = os.ReadFile(current)
	}

	// The second serve gets a cancelled ctx, so it stops at once if it
	// starts serving.
	stopped, stop := context.WithCancel(context.Background())
	stop()
	if err := serve(stopped, []string{"-addr", "127.0.0.1:0"}); err == nil {
		t.Error("a second serve on the same directory succeeded")
	}
	got, err := os.ReadFile(current)
	if err != nil {
		t.Error(err)
	} else if string(got) != string(want) {
		t.Errorf("current = %q, want %q", got, want)
	}
	cancel()
	if err := <-served; err != nil {
		t.Errorf("the first serve: %v", err)
	}
}
