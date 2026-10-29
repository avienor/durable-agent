package durable

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/avienor/iona/internal/model"
	"github.com/avienor/iona/internal/tool"
)

// A turn that fails with retryable errors is asked again after each backoff,
// and only the last attempt's answer goes back as history.
func TestAskRetries(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa")}, reason: model.StopError, err: errBroken},
		{reason: model.StopError, err: &model.Error{HTTPStatus: http.StatusServiceUnavailable}},
		{deltas: []model.TextDelta{text(0, "Paris")}},
		{deltas: []model.TextDelta{text(0, "Berlin")}},
	}}
	h := open(t, m)
	c := useClock(h)

	var begun []int
	out := Output{Begin: func(_ ID, n int) error { begun = append(begun, n); return nil }}
	id, err := h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, out)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if want := []int{1, 2, 3}; !slices.Equal(begun, want) {
		t.Errorf("attempts begun %v, want %v", begun, want)
	}
	if want := []time.Duration{time.Second, 2 * time.Second}; !slices.Equal(c.slept, want) {
		t.Errorf("waited %v, want %v", c.slept, want)
	}
	conv, err := h.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	var stored []string
	for _, a := range conv.Runs[0].Turns[0].Attempts {
		stored = append(stored, fmt.Sprintf("%s %q", a.Answer.StopReason, a.Answer.Text()))
	}
	if want := []string{`error "Pa"`, `error ""`, `stop "Paris"`}; !slices.Equal(stored, want) {
		t.Errorf("stored attempts %v, want %v", stored, want)
	}

	if _, err := h.Ask(t.Context(), Question{Conversation: id, Text: "And Germany?", Model: "gpt-a"}, Output{}); err != nil {
		t.Fatalf("Ask -c: %v", err)
	}
	if got, want := m.requests[3].Messages[1], assistant("gpt-a", model.Stop, model.Text{Text: "Paris"}); !reflect.DeepEqual(got, want) {
		t.Errorf("history holds %+v, want only the last attempt: %+v", got, want)
	}
}

func TestAskRetriesOnlyWhatMayPass(t *testing.T) {
	tests := []struct {
		name       string
		reply      fakeReply
		failOutput bool // Output.Text fails
		retry      bool
	}{
		{name: "broken stream", reply: fakeReply{reason: model.StopError, err: errBroken}, retry: true},
		{name: "HTTP 500", reply: fakeReply{reason: model.StopError, err: &model.Error{HTTPStatus: 500}}, retry: true},
		{name: "HTTP 429", reply: fakeReply{reason: model.StopError, err: &model.Error{HTTPStatus: 429, Code: "rate_limit_exceeded"}}, retry: true},
		{name: "plan usage ran out", reply: fakeReply{reason: model.StopError, err: &model.Error{HTTPStatus: 429, Code: "subscription_sharing_usage_limit_exceeded"}}},
		{name: "HTTP 400", reply: fakeReply{reason: model.StopError, err: &model.Error{HTTPStatus: 400}}},
		{name: "response.failed", reply: fakeReply{reason: model.StopError, err: &model.Error{HTTPStatus: 200, Code: "server_error"}}},
		{name: "aborted", reply: fakeReply{reason: model.StopAborted, err: context.Canceled}},
		{name: "output failed", reply: fakeReply{deltas: []model.TextDelta{text(0, "Pa")}}, failOutput: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &fakeModel{replies: []fakeReply{tt.reply, {deltas: []model.TextDelta{text(0, "Paris")}}}}
			h := open(t, m)
			useClock(h)

			var out Output
			if tt.failOutput {
				out.Text = func(model.TextDelta) error { return errors.New("stdout closed") }
			}
			h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, out)
			if retried := len(m.requests) == 2; retried != tt.retry {
				t.Errorf("retried = %v, want %v", retried, tt.retry)
			}
		})
	}
}

// After the fifth failure the run ends with the last failure, and the
// conversation can go on.
func TestAskGivesUpAfterFiveAttempts(t *testing.T) {
	m := &fakeModel{}
	for range 5 {
		m.replies = append(m.replies, fakeReply{reason: model.StopError, err: errBroken})
	}
	m.replies = append(m.replies, fakeReply{deltas: []model.TextDelta{text(0, "Berlin")}})
	h := open(t, m)
	c := useClock(h)

	id, err := h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, Output{})
	if !errors.Is(err, model.ErrBrokenStream) {
		t.Fatalf("Ask err = %v, want the last failure", err)
	}
	if len(m.requests) != 5 {
		t.Errorf("sent %d requests, want 5", len(m.requests))
	}
	if want := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}; !slices.Equal(c.slept, want) {
		t.Errorf("waited %v, want %v", c.slept, want)
	}
	if _, err := h.Ask(t.Context(), Question{Conversation: id, Text: "And Germany?", Model: "gpt-a"}, Output{}); err != nil {
		t.Errorf("Ask -c after the run gave up: %v", err)
	}
}

// Ctrl-C during a backoff ends the run as aborted, and no new attempt starts.
func TestAskAbortedDuringBackoff(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa")}, reason: model.StopError, err: errBroken},
		{deltas: []model.TextDelta{text(0, "Berlin")}},
	}}
	h := open(t, m)
	useClock(h)
	h.sleep = func(context.Context, time.Duration) error { return context.Canceled }

	id, err := h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, Output{})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, model.ErrBrokenStream) {
		t.Fatalf("Ask err = %v, want the cancel and the failure before it", err)
	}
	if _, err := h.Ask(t.Context(), Question{Conversation: id, Text: "And Germany?", Model: "gpt-a"}, Output{}); err != nil {
		t.Fatalf("Ask -c after the abort: %v", err)
	}
	if len(m.requests) != 2 {
		t.Errorf("sent %d requests, want the first attempt and the follow-up", len(m.requests))
	}
	if got, want := m.requests[1].Messages[1], assistant("gpt-a", model.StopAborted, model.Text{Text: "Pa"}); !reflect.DeepEqual(got, want) {
		t.Errorf("history holds %+v, want %+v", got, want)
	}
}

// A stream can break after a whole tool call arrived. That call never runs,
// so it has a result saying so, and a Ctrl-C during the backoff leaves a
// history the next question can send.
func TestAskAbortedDuringBackoffAfterACall(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{callTo("c1", "echo", "hi")}, reason: model.StopError, err: errBroken},
		{deltas: []model.TextDelta{text(0, "Berlin")}},
	}}
	h := openWith(t, m, Config{Tools: []tool.Tool{echo}})
	useClock(h)
	h.sleep = func(context.Context, time.Duration) error { return context.Canceled }

	id, err := h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, Output{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Ask err = %v, want the cancel", err)
	}
	if _, err := h.Ask(t.Context(), Question{Conversation: id, Text: "And Germany?", Model: "gpt-a"}, Output{}); err != nil {
		t.Fatalf("Ask -c after the abort: %v", err)
	}
	history := m.requests[1].Messages
	res, ok := history[2].(model.ToolResultMessage)
	if !ok || res.CallID != "c1" || !res.IsError || !strings.Contains(res.Text, errCallNotRun.Error()) {
		t.Errorf("after the call comes %+v, want a result saying c1 did not run", history[2])
	}
}
