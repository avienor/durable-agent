package durable

import (
	"context"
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
func TestRetries(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa")}, reason: model.StopError, err: errBroken},
		{reason: model.StopError, err: &model.Error{HTTPStatus: http.StatusServiceUnavailable}},
		{deltas: []model.TextDelta{text(0, "Paris")}},
		{deltas: []model.TextDelta{text(0, "Berlin")}},
	}}
	h := open(t, m)
	c := useClock(h)

	id, evs := ask(t, h, ID{}, "gpt-a", "Capital of France?")
	var begun []int
	for _, ev := range evs {
		if a, ok := ev.(AttemptStarted); ok {
			begun = append(begun, a.Attempt)
		}
	}
	if want := []int{1, 2, 3}; !slices.Equal(begun, want) || end(evs) != (RunAnswered{}) {
		t.Errorf("attempts begun %v, ending with %+v; want %v, answered", begun, end(evs), want)
	}
	if want := []time.Duration{time.Second, 2 * time.Second}; !slices.Equal(c.slept, want) {
		t.Errorf("waited %v, want %v", c.slept, want)
	}
	conv, err := h.Read(id, Window{})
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

	ask(t, h, id, "gpt-a", "And Germany?")
	if got, want := m.requests[3].Messages[1], assistant("gpt-a", model.Stop, model.Text{Text: "Paris"}); !reflect.DeepEqual(got, want) {
		t.Errorf("history holds %+v, want only the last attempt: %+v", got, want)
	}
}

// Only a failure that may pass is retried. One that ends the run says so,
// and says when it needs the frontend's advice.
func TestRetriesOnlyWhatMayPass(t *testing.T) {
	tests := []struct {
		name  string
		reply fakeReply
		retry bool
		kind  FailureKind
	}{
		{name: "broken stream", reply: fakeReply{reason: model.StopError, err: errBroken}, retry: true},
		{name: "HTTP 500", reply: fakeReply{reason: model.StopError, err: &model.Error{HTTPStatus: 500}}, retry: true},
		{name: "HTTP 429", reply: fakeReply{reason: model.StopError, err: &model.Error{HTTPStatus: 429, Code: "rate_limit_exceeded"}}, retry: true},
		{name: "plan usage ran out", reply: fakeReply{reason: model.StopError, err: &model.Error{HTTPStatus: 429, Code: "subscription_sharing_usage_limit_exceeded"}}, kind: FailureUsageLimit},
		{name: "HTTP 400", reply: fakeReply{reason: model.StopError, err: &model.Error{HTTPStatus: 400}}},
		{name: "response.failed", reply: fakeReply{reason: model.StopError, err: &model.Error{HTTPStatus: 200, Code: "server_error"}}},
		{name: "aborted", reply: fakeReply{reason: model.StopAborted, err: context.Canceled}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &fakeModel{replies: []fakeReply{tt.reply, {deltas: []model.TextDelta{text(0, "Paris")}}}}
			h := open(t, m)
			useClock(h)

			id, evs := ask(t, h, ID{}, "gpt-a", "Capital of France?")
			var want Event
			switch {
			case tt.retry:
				want = RunAnswered{}
			case tt.reply.reason == model.StopAborted:
				want = RunAborted{}
			default:
				want = RunFailed{Failure: tt.reply.err.Error(), Kind: tt.kind}
			}
			if retried := len(m.requests) == 2; retried != tt.retry || !reflect.DeepEqual(end(evs), want) {
				t.Errorf("retried = %v, ended with %+v; want %v, %+v", retried, end(evs), tt.retry, want)
			}
			if want, ok := want.(RunFailed); ok {
				c, err := h.Read(id, Window{})
				if err != nil {
					t.Fatal(err)
				}
				attempts := c.Runs[0].Turns[0].Attempts
				if last := attempts[len(attempts)-1]; last.Failure != want.Failure || last.Kind != want.Kind {
					t.Errorf("the stored attempt failed with %q, kind %d; want %q, kind %d", last.Failure, last.Kind, want.Failure, want.Kind)
				}
			}
		})
	}
}

// After the fifth failure the run ends with the last failure, and the
// conversation can go on.
func TestGivesUpAfterFiveAttempts(t *testing.T) {
	m := &fakeModel{}
	for range 5 {
		m.replies = append(m.replies, fakeReply{reason: model.StopError, err: errBroken})
	}
	m.replies = append(m.replies, fakeReply{deltas: []model.TextDelta{text(0, "Berlin")}})
	h := open(t, m)
	c := useClock(h)

	id, evs := ask(t, h, ID{}, "gpt-a", "Capital of France?")
	if want := (RunFailed{Failure: errBroken.Error()}); end(evs) != want {
		t.Fatalf("run ended with %+v, want %+v", end(evs), want)
	}
	if len(m.requests) != 5 {
		t.Errorf("sent %d requests, want 5", len(m.requests))
	}
	if want := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}; !slices.Equal(c.slept, want) {
		t.Errorf("waited %v, want %v", c.slept, want)
	}
	if _, evs := ask(t, h, id, "gpt-a", "And Germany?"); end(evs) != (RunAnswered{}) {
		t.Errorf("follow-up after the run gave up ended with %+v", end(evs))
	}
}

// An abort during a backoff ends the run as aborted, and no new attempt
// starts.
func TestAbortedDuringBackoff(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa")}, reason: model.StopError, err: errBroken},
		{deltas: []model.TextDelta{text(0, "Berlin")}},
	}}
	h := open(t, m)
	useClock(h)
	h.sleep = func(context.Context, time.Duration, <-chan struct{}) (bool, error) { return false, context.Canceled }

	id, evs := ask(t, h, ID{}, "gpt-a", "Capital of France?")
	if end(evs) != (RunAborted{}) {
		t.Fatalf("run ended with %+v, want it aborted", end(evs))
	}
	ask(t, h, id, "gpt-a", "And Germany?")
	if len(m.requests) != 2 {
		t.Errorf("sent %d requests, want the first attempt and the follow-up", len(m.requests))
	}
	if got, want := m.requests[1].Messages[1], assistant("gpt-a", model.StopAborted, model.Text{Text: "Pa"}); !reflect.DeepEqual(got, want) {
		t.Errorf("history holds %+v, want %+v", got, want)
	}
}

// A stream can break after a whole tool call arrived. That call never runs,
// so it has a result saying so, and an abort during the backoff leaves a
// history the next input can send.
func TestAbortedDuringBackoffAfterACall(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{callTo("c1", "echo", "hi")}, reason: model.StopError, err: errBroken},
		{deltas: []model.TextDelta{text(0, "Berlin")}},
	}}
	h := openWith(t, m, Config{Tools: []tool.Tool{echo}})
	useClock(h)
	h.sleep = func(context.Context, time.Duration, <-chan struct{}) (bool, error) { return false, context.Canceled }

	id, evs := ask(t, h, ID{}, "gpt-a", "Capital of France?")
	if end(evs) != (RunAborted{}) {
		t.Fatalf("run ended with %+v, want it aborted", end(evs))
	}
	ask(t, h, id, "gpt-a", "And Germany?")
	history := m.requests[1].Messages
	res, ok := history[2].(model.ToolResultMessage)
	if !ok || res.CallID != "c1" || !res.IsError || !strings.Contains(res.Text, errCallNotRun.Error()) {
		t.Errorf("after the call comes %+v, want a result saying c1 did not run", history[2])
	}
}
