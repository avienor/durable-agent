package model

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// request is what the fake server saw of one request.
type request struct {
	Method string
	Path   string
	Auth   string
	Body   map[string]any
}

// fake is a stand-in for the API that records every request it serves.
type fake struct {
	mu   sync.Mutex
	reqs []request
}

func (f *fake) requests() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

// newFake returns a client whose requests go to serve.
func newFake(t *testing.T, serve http.HandlerFunc) (*Client, *fake) {
	f := &fake{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		req := request{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization")}
		if len(data) > 0 {
			if err := json.Unmarshal(data, &req.Body); err != nil {
				t.Errorf("request body is not JSON: %v\n%s", err, data)
			}
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, req)
		f.mu.Unlock()
		serve(w, r)
	}))
	t.Cleanup(srv.Close)
	return newClient(testToken, srv.URL), f
}

func testToken(context.Context) (string, error) { return "test-token", nil }

const testRequestID = "req_test"

// stream answers with the events in testdata/name.
func stream(t *testing.T, name string) http.HandlerFunc {
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Oai-Request-Id", testRequestID)
		w.Write(data)
	}
}

// reply answers with status and a JSON body.
func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Oai-Request-Id", testRequestID)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func ask(question string) Request {
	return Request{
		Model:        "gpt-test",
		Instructions: "Answer briefly.",
		Messages:     []Message{UserText(question)},
	}
}

// collect returns an onText that records every delta.
func collect(deltas *[]TextDelta) func(TextDelta) error {
	return func(d TextDelta) error {
		*deltas = append(*deltas, d)
		return nil
	}
}

func TestTurnStreamsAnAnswer(t *testing.T) {
	c, f := newFake(t, stream(t, "completed.sse"))

	var deltas []TextDelta
	msg, err := c.Turn(t.Context(), ask("Capital of France?"), collect(&deltas))
	if err != nil {
		t.Fatal(err)
	}

	// The message is the second output item, after a reasoning item, but it
	// is the first part of Iona's message.
	want := []TextDelta{{Part: 0, Text: "Par"}, {Part: 0, Text: "is."}}
	if !slices.Equal(deltas, want) {
		t.Errorf("deltas = %v, want %v", deltas, want)
	}
	if msg.Role != RoleAssistant || msg.StopReason != Stop || msg.Model != "gpt-test" || msg.Text() != "Paris." {
		t.Errorf("message = %+v, want a stopped assistant message %q from gpt-test", msg, "Paris.")
	}

	reqs := f.requests()
	if len(reqs) != 1 {
		t.Fatalf("server got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Method != http.MethodPost || r.Path != "/responses" || r.Auth != "Bearer test-token" {
		t.Errorf("request = %s %s with %q, want POST /responses with the bearer token", r.Method, r.Path, r.Auth)
	}
	for key, want := range map[string]any{
		"model": "gpt-test", "instructions": "Answer briefly.", "store": false, "stream": true,
	} {
		if r.Body[key] != want {
			t.Errorf("body[%q] = %v, want %v", key, r.Body[key], want)
		}
	}
	// The plan-usage docs reject these; history goes in input instead.
	for _, key := range []string{"previous_response_id", "conversation", "max_output_tokens", "temperature", "user"} {
		if _, ok := r.Body[key]; ok {
			t.Errorf("body sets %q", key)
		}
	}
	assertJSON(t, r.Body["input"], `[
		{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Capital of France?"}]}
	]`)
}

// An answer sent back as history carries what OpenAI needs to recognise it:
// its item ID and phase.
func TestTurnSendsAnswersBackAsHistory(t *testing.T) {
	c, f := newFake(t, stream(t, "completed.sse"))

	first := ask("Capital of France?")
	answer, err := c.Turn(t.Context(), first, nil)
	if err != nil {
		t.Fatal(err)
	}
	second := first
	second.Messages = append(slices.Clone(first.Messages), answer, UserText("And of Italy?"))
	if _, err := c.Turn(t.Context(), second, nil); err != nil {
		t.Fatal(err)
	}

	assertJSON(t, f.requests()[1].Body["input"], `[
		{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Capital of France?"}]},
		{"type": "message", "role": "assistant", "id": "msg_1", "phase": "final_answer", "status": "completed",
		 "content": [{"type": "output_text", "text": "Paris.", "annotations": []}]},
		{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "And of Italy?"}]}
	]`)
}

// However the stream ends early, the text that arrived comes back.
func TestTurnKeepsPartialAnswer(t *testing.T) {
	tests := []struct {
		fixture string
		code    string // the server's error code, if it sent one
		broken  bool   // the stream broke, rather than the server reporting a failure
	}{
		{fixture: "interrupted.sse", broken: true},
		{fixture: "incomplete.sse"},
		{fixture: "failed.sse", code: "subscription_sharing_usage_limit_exceeded"},
		{fixture: "error-event.sse", code: "server_error"},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			c, _ := newFake(t, stream(t, tt.fixture))

			var deltas []TextDelta
			msg, err := c.Turn(t.Context(), ask("Capital of France?"), collect(&deltas))
			if err == nil {
				t.Fatal("Turn succeeded, want an error")
			}
			if msg.Role != RoleAssistant || msg.StopReason != StopError || msg.Text() != "Par" {
				t.Errorf("message = %+v, want an assistant message stopped by an error holding %q", msg, "Par")
			}
			if len(deltas) != 1 {
				t.Errorf("onText got %v, want the one delta that arrived", deltas)
			}
			if errors.Is(err, ErrBrokenStream) != tt.broken {
				t.Errorf("errors.Is(err, ErrBrokenStream) = %v, want %v (err = %v)", !tt.broken, tt.broken, err)
			}

			if tt.code == "" {
				return
			}
			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v, want an *Error", err)
			}
			if apiErr.Code != tt.code || apiErr.HTTPStatus != http.StatusOK || apiErr.RequestID != testRequestID {
				t.Errorf("err = %+v, want code %q, status 200 and request ID %q", apiErr, tt.code, testRequestID)
			}
		})
	}
}

func TestTurnUsageLimitMidStream(t *testing.T) {
	c, _ := newFake(t, stream(t, "failed.sse"))

	_, err := c.Turn(t.Context(), ask("Capital of France?"), nil)
	if !errors.Is(err, ErrUsageLimit) {
		t.Errorf("err = %v, want it to match ErrUsageLimit", err)
	}
}

// A request the server refuses before streaming comes back as an *Error with
// everything the server said about it, and an empty assistant message.
func TestTurnRefused(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		want       Error
		usageLimit bool
	}{
		{
			name:   "usage limit",
			status: http.StatusTooManyRequests,
			body:   `{"error": {"code": "subscription_sharing_usage_limit_exceeded", "message": "Usage limit reached.", "param": null}}`,
			want: Error{
				HTTPStatus: http.StatusTooManyRequests, Code: "subscription_sharing_usage_limit_exceeded",
				Message: "Usage limit reached.", RequestID: testRequestID,
			},
			usageLimit: true,
		},
		{
			name:   "unsupported capability",
			status: http.StatusBadRequest,
			body:   `{"error": {"code": "subscription_sharing_unsupported_capability", "message": "Not supported.", "param": "tools"}}`,
			want: Error{
				HTTPStatus: http.StatusBadRequest, Code: "subscription_sharing_unsupported_capability",
				Message: "Not supported.", Param: "tools", RequestID: testRequestID,
			},
		},
		{
			name:   "detail body",
			status: http.StatusUnauthorized,
			body:   `{"detail": "Direct plan usage is not enabled."}`,
			want: Error{
				HTTPStatus: http.StatusUnauthorized, Message: "Direct plan usage is not enabled.", RequestID: testRequestID,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newFake(t, reply(tt.status, tt.body))

			var deltas []TextDelta
			msg, err := c.Turn(t.Context(), ask("Capital of France?"), collect(&deltas))
			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v, want an *Error", err)
			}
			if *apiErr != tt.want {
				t.Errorf("err = %+v, want %+v", *apiErr, tt.want)
			}
			if errors.Is(err, ErrUsageLimit) != tt.usageLimit {
				t.Errorf("errors.Is(err, ErrUsageLimit) = %v, want %v", !tt.usageLimit, tt.usageLimit)
			}
			// Even a turn that got no answer says which model it asked, so
			// M3 can store it as history.
			if msg.Role != RoleAssistant || msg.StopReason != StopError || msg.Model != "gpt-test" || len(msg.Content) != 0 || len(deltas) != 0 {
				t.Errorf("message = %+v after deltas %v, want an empty assistant message from gpt-test stopped by an error", msg, deltas)
			}
		})
	}
}

// Cancelling the context mid-answer stops the turn as aborted, keeping the
// text that arrived.
func TestTurnAborted(t *testing.T) {
	head, err := os.ReadFile(filepath.Join("testdata", "interrupted.sse"))
	if err != nil {
		t.Fatal(err)
	}
	c, _ := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write(head)
		w.(http.Flusher).Flush()
		<-r.Context().Done() // the rest of the answer never comes
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	msg, err := c.Turn(ctx, ask("Capital of France?"), func(TextDelta) error {
		cancel() // the user pressed Ctrl-C after the first delta
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if msg.StopReason != StopAborted || msg.Text() != "Par" {
		t.Errorf("message = %+v, want an aborted message holding %q", msg, "Par")
	}
}

// A cancel stops the turn even when the rest of the answer has already
// arrived: onText sees nothing after it.
func TestTurnAbortedWithAnswerBuffered(t *testing.T) {
	c, _ := newFake(t, stream(t, "completed.sse"))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var deltas []TextDelta
	msg, err := c.Turn(ctx, ask("Capital of France?"), func(d TextDelta) error {
		deltas = append(deltas, d)
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if len(deltas) != 1 || msg.StopReason != StopAborted || msg.Text() != "Par" {
		t.Errorf("message = %+v after deltas %v, want an aborted message holding only %q", msg, deltas, "Par")
	}
}

// When onText fails, the turn stops at once: no more deltas, and the message
// holds only the text onText was given.
func TestTurnStopsWhenOnTextFails(t *testing.T) {
	c, _ := newFake(t, stream(t, "completed.sse"))
	errFull := errors.New("disk full")

	calls := 0
	msg, err := c.Turn(t.Context(), ask("Capital of France?"), func(TextDelta) error {
		calls++
		return errFull
	})
	if !errors.Is(err, errFull) || errors.Is(err, ErrBrokenStream) {
		t.Errorf("err = %v, want it to wrap onText's error and not be a broken stream", err)
	}
	if calls != 1 {
		t.Errorf("onText called %d times, want 1", calls)
	}
	if msg.StopReason != StopError || msg.Text() != "Par" {
		t.Errorf("message = %+v, want one stopped by an error holding %q", msg, "Par")
	}
}

func TestTurnWithoutToken(t *testing.T) {
	c, f := newFake(t, stream(t, "completed.sse"))
	errSignedOut := errors.New("not signed in")
	c.accessToken = func(context.Context) (string, error) { return "", errSignedOut }

	msg, err := c.Turn(t.Context(), ask("Capital of France?"), nil)
	if !errors.Is(err, errSignedOut) {
		t.Errorf("err = %v, want the token error", err)
	}
	if msg.Role != RoleAssistant || msg.StopReason != StopError {
		t.Errorf("message = %+v, want an assistant message stopped by an error", msg)
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("server got %d requests, want none", n)
	}
}

// History that could not have come from Iona is refused before anything is
// sent.
func TestTurnRefusesBadHistory(t *testing.T) {
	tests := map[string][]Message{
		"no messages":                  nil,
		"unknown role":                 {{Role: "system", Content: []Part{Text{Text: "Be terse."}}}},
		"assistant without a stop":     {UserText("Hi"), {Role: RoleAssistant, Content: []Part{Text{Text: "Hello"}}, Model: "gpt-test"}},
		"assistant without a model":    {UserText("Hi"), {Role: RoleAssistant, Content: []Part{Text{Text: "Hello"}}, StopReason: Stop}},
		"user with a stop reason":      {{Role: RoleUser, Content: []Part{Text{Text: "Hi"}}, StopReason: Stop}},
		"user with a model":            {{Role: RoleUser, Content: []Part{Text{Text: "Hi"}}, Model: "gpt-test"}},
		"nil part":                     {{Role: RoleUser, Content: []Part{nil}}},
		"user text with opaque data":   {{Role: RoleUser, Content: []Part{Text{Text: "Hi", Opaque: `{"v":1,"id":"msg_1"}`}}}},
		"assistant with broken opaque": {UserText("Hi"), {Role: RoleAssistant, Content: []Part{Text{Text: "Hello", Opaque: "{"}}, StopReason: Stop, Model: "gpt-test"}},
	}
	for name, history := range tests {
		t.Run(name, func(t *testing.T) {
			c, f := newFake(t, stream(t, "completed.sse"))

			_, err := c.Turn(t.Context(), Request{Model: "gpt-test", Messages: history}, nil)
			if err == nil {
				t.Error("Turn succeeded, want an error")
			}
			if n := len(f.requests()); n != 0 {
				t.Errorf("server got %d requests, want none", n)
			}
		})
	}
}

func TestModels(t *testing.T) {
	c, f := newFake(t, reply(http.StatusOK, `{"models": [
		{"slug": "gpt-b", "display_name": "GPT B", "visibility": "list"},
		{"slug": "gpt-internal", "display_name": "Internal", "visibility": "hide"},
		{"slug": "gpt-a", "display_name": "GPT A", "visibility": "list"}
	]}`))

	slugs, err := c.Models(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"gpt-a", "gpt-b"}; !slices.Equal(slugs, want) {
		t.Errorf("Models = %v, want %v", slugs, want)
	}
	r := f.requests()[0]
	if r.Method != http.MethodGet || r.Path != "/models" || r.Auth != "Bearer test-token" {
		t.Errorf("request = %s %s with %q, want GET /models with the bearer token", r.Method, r.Path, r.Auth)
	}
}

func TestModelsRefused(t *testing.T) {
	c, _ := newFake(t, reply(http.StatusForbidden, `{"error": {"code": "subscription_sharing_user_not_eligible", "message": "Not eligible."}}`))

	_, err := c.Models(t.Context())
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusForbidden || apiErr.Code != "subscription_sharing_user_not_eligible" {
		t.Errorf("err = %v, want an *Error with status 403 and the server's code", err)
	}
}

// The message names everything someone needs to report the failure.
func TestErrorMessage(t *testing.T) {
	err := &Error{HTTPStatus: 429, Code: "subscription_sharing_usage_limit_exceeded", Message: "Usage limit reached.", RequestID: "req_1"}
	got := err.Error()
	for _, want := range []string{"429", "subscription_sharing_usage_limit_exceeded", "Usage limit reached.", "req_1"} {
		if !strings.Contains(got, want) {
			t.Errorf("Error() = %q, missing %q", got, want)
		}
	}
}

// assertJSON fails t unless got, decoded from JSON, equals the JSON in want.
func assertJSON(t *testing.T, got any, want string) {
	t.Helper()
	var w any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad want JSON: %v", err)
	}
	g, _ := json.Marshal(got)
	wb, _ := json.Marshal(w)
	if string(g) != string(wb) {
		t.Errorf("got  %s\nwant %s", g, wb)
	}
}
