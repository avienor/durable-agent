package chatgpt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/avienor/durable-agent/model"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type request struct {
	Method string
	Path   string
	Auth   string
	Body   map[string]any
}

type fake struct {
	mu   sync.Mutex
	reqs []request
}

func (f *fake) requests() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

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

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Oai-Request-Id", testRequestID)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func ask(question string) model.Request {
	return model.Request{
		Model:        "gpt-test",
		Instructions: "Answer briefly.",
		Messages:     []model.HistoryMessage{model.UserText(question)},
	}
}

func collect(deltas *[]model.TextDelta) func(model.TextDelta) error {
	return func(d model.TextDelta) error {
		*deltas = append(*deltas, d)
		return nil
	}
}

func TestTurnStreamsAnAnswer(t *testing.T) {
	c, f := newFake(t, stream(t, "completed.sse"))

	var deltas []model.TextDelta
	msg, err := c.Turn(t.Context(), ask("Capital of France?"), collect(&deltas))
	if err != nil {
		t.Fatal(err)
	}

	want := []model.TextDelta{{Part: 0, Text: "Par"}, {Part: 0, Text: "is."}}
	if !slices.Equal(deltas, want) {
		t.Errorf("deltas = %v, want %v", deltas, want)
	}
	if msg.Role != model.RoleAssistant || msg.StopReason != model.Stop || msg.Model != "gpt-test" || msg.Text() != "Paris." {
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

// An empty effort leaves the choice to the server.
func TestTurnSendsTheEffort(t *testing.T) {
	for _, tt := range []struct {
		effort model.Effort
		want   any
	}{{"high", map[string]any{"effort": "high"}}, {"", nil}} {
		c, f := newFake(t, stream(t, "completed.sse"))
		req := ask("Capital of France?")
		req.Effort = tt.effort

		if _, err := c.Turn(t.Context(), req, nil); err != nil {
			t.Fatal(err)
		}
		got, sent := f.requests()[0].Body["reasoning"]
		if tt.want == nil && sent || tt.want != nil && !reflect.DeepEqual(got, tt.want) {
			t.Errorf("effort %q: body[reasoning] = %v, want %v", tt.effort, got, tt.want)
		}
	}
}

// The tokens come from the usage the server reports with the response.
func TestTurnReportsUsage(t *testing.T) {
	c, _ := newFake(t, stream(t, "completed.sse"))

	msg, err := c.Turn(t.Context(), ask("Capital of France?"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := (model.Usage{Input: 12, Output: 3}); msg.Usage != want {
		t.Errorf("usage = %+v, want %+v", msg.Usage, want)
	}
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
	second.Messages = append(slices.Clone(first.Messages), answer, model.UserText("And of Italy?"))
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

func TestTurnSendsWhenTheUserWrote(t *testing.T) {
	c, f := newFake(t, stream(t, "completed.sse"))

	msg := model.UserText("Good morning.")
	msg.Sent = time.Date(2026, 11, 26, 9, 5, 0, 0, time.FixedZone("", 3*60*60))
	req := ask("")
	req.Messages = []model.HistoryMessage{msg}
	if _, err := c.Turn(t.Context(), req, nil); err != nil {
		t.Fatal(err)
	}

	assertJSON(t, f.requests()[0].Body["input"], `[
		{"type": "message", "role": "user", "content": [
			{"type": "input_text", "text": "2026-11-26 Thu 09:05 +03:00"},
			{"type": "input_text", "text": "Good morning."}
		]}
	]`)
}

func TestTurnSendsTheTimeNow(t *testing.T) {
	c, f := newFake(t, stream(t, "tool-calls.sse"))

	req := ask("List the files.")
	req.Now = time.Date(2026, 11, 26, 9, 7, 0, 0, time.FixedZone("", 3*60*60))
	answer, err := c.Turn(t.Context(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Messages = append(slices.Clone(req.Messages), answer)
	for _, call := range answer.ToolCalls() {
		req.Messages = append(req.Messages, model.ToolResultMessage{CallID: call.ID, Name: call.Name, Text: "a.go"})
	}
	if _, err := c.Turn(t.Context(), req, nil); err != nil {
		t.Fatal(err)
	}

	reqs := f.requests()
	assertJSON(t, reqs[0].Body["input"], `[
		{"type": "message", "role": "user", "content": [
			{"type": "input_text", "text": "List the files."},
			{"type": "input_text", "text": "Now: 2026-11-26 Thu 09:07 +03:00"}
		]}
	]`)
	if second, _ := json.Marshal(reqs[1].Body["input"]); strings.Contains(string(second), "Now:") {
		t.Errorf("a request whose history ends with tool results sent the time now: %s", second)
	}
}

var readSpec = model.ToolSpec{
	Name:        "read",
	Description: "Read a file.",
	Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}`),
}

func TestTurnReturnsToolCalls(t *testing.T) {
	c, f := newFake(t, stream(t, "tool-calls.sse"))

	req := ask("Read go.mod and GLOSSARY.md.")
	req.Tools = []model.ToolSpec{readSpec}
	msg, err := c.Turn(t.Context(), req, nil)
	if err != nil {
		t.Fatal(err)
	}

	want := []model.Part{
		model.Text{Text: "Reading both.", Opaque: `{"v":1,"id":"msg_1","phase":"commentary"}`},
		model.ToolCall{ID: "call_1", Name: "read", Arguments: `{"path": "go.mod"}`, Opaque: `{"v":1,"id":"fc_1"}`},
		model.ToolCall{ID: "call_2", Name: "read", Arguments: `{"path": "GLOSSARY.md"}`, Opaque: `{"v":1,"id":"fc_2"}`},
	}
	if !slices.Equal(msg.Content, want) {
		t.Errorf("content = %#v\nwant %#v", msg.Content, want)
	}
	if n := len(msg.ToolCalls()); n != 2 {
		t.Errorf("ToolCalls() returned %d calls, want 2", n)
	}
	assertJSON(t, f.requests()[0].Body["tools"], `[
		{"type": "function", "name": "read", "description": "Read a file.", "strict": true,
		 "parameters": {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"], "additionalProperties": false}}
	]`)
}

func TestTurnSendsToolCallsAndResultsBack(t *testing.T) {
	c, f := newFake(t, stream(t, "tool-calls.sse"))

	first := ask("Read go.mod and GLOSSARY.md.")
	first.Tools = []model.ToolSpec{readSpec}
	answer, err := c.Turn(t.Context(), first, nil)
	if err != nil {
		t.Fatal(err)
	}
	second := first
	second.Messages = append(slices.Clone(first.Messages), answer,
		model.ToolResultMessage{CallID: "call_1", Name: "read", Text: "module x"},
		model.ToolResultMessage{CallID: "call_2", Name: "read", Text: "error: no such file", IsError: true},
	)
	if _, err := c.Turn(t.Context(), second, nil); err != nil {
		t.Fatal(err)
	}

	assertJSON(t, f.requests()[1].Body["input"], `[
		{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Read go.mod and GLOSSARY.md."}]},
		{"type": "message", "role": "assistant", "id": "msg_1", "phase": "commentary", "status": "completed",
		 "content": [{"type": "output_text", "text": "Reading both.", "annotations": []}]},
		{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "read", "arguments": "{\"path\": \"go.mod\"}", "status": "completed"},
		{"type": "function_call", "id": "fc_2", "call_id": "call_2", "name": "read", "arguments": "{\"path\": \"GLOSSARY.md\"}", "status": "completed"},
		{"type": "function_call_output", "call_id": "call_1", "output": "module x"},
		{"type": "function_call_output", "call_id": "call_2", "output": "error: no such file"}
	]`)
}

func TestTurnKeepsPartialAnswer(t *testing.T) {
	tests := []struct {
		fixture string
		code    string
		broken  bool
	}{
		{fixture: "interrupted.sse", broken: true},
		{fixture: "incomplete.sse"},
		{fixture: "failed.sse", code: "subscription_sharing_usage_limit_exceeded"},
		{fixture: "error-event.sse", code: "server_error"},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			c, _ := newFake(t, stream(t, tt.fixture))

			var deltas []model.TextDelta
			msg, err := c.Turn(t.Context(), ask("Capital of France?"), collect(&deltas))
			if err == nil {
				t.Fatal("Turn succeeded, want an error")
			}
			if msg.Role != model.RoleAssistant || msg.StopReason != model.StopError || msg.Text() != "Par" {
				t.Errorf("message = %+v, want an assistant message stopped by an error holding %q", msg, "Par")
			}
			if len(deltas) != 1 {
				t.Errorf("onText got %v, want the one delta that arrived", deltas)
			}
			if errors.Is(err, model.ErrBrokenStream) != tt.broken {
				t.Errorf("errors.Is(err, ErrBrokenStream) = %v, want %v (err = %v)", !tt.broken, tt.broken, err)
			}
			if errors.Is(err, model.ErrBusy) {
				t.Errorf("err = %v matches ErrBusy, want it not to", err)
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
	if !errors.Is(err, model.ErrUsageLimit) {
		t.Errorf("err = %v, want it to match ErrUsageLimit", err)
	}
}

// The stream event is the one Codex's tests record for a request that did
// not fit (codex-rs/codex-api/src/sse/responses.rs).
func TestTurnContextOverflow(t *testing.T) {
	failed := `event: response.failed
data: {"type":"response.failed","sequence_number":3,"response":{"id":"resp_1","object":"response","status":"failed","error":{"code":"context_length_exceeded","message":"Your input exceeds the context window of this model. Please adjust your input and try again."},"usage":null}}

`
	tests := map[string]http.HandlerFunc{
		"refused": reply(http.StatusBadRequest, `{"error": {"code": "context_length_exceeded", "message": "Your input exceeds the context window of this model.", "param": "input"}}`),
		"mid-stream": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, failed)
		},
	}
	for name, handler := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newFake(t, handler)
			_, err := c.Turn(t.Context(), ask("Capital of France?"), nil)
			if !errors.Is(err, model.ErrContextOverflow) || errors.Is(err, model.ErrBusy) {
				t.Errorf("err = %v, want it to match ErrContextOverflow and not ErrBusy", err)
			}
		})
	}
}

func TestTurnRefused(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		want       Error
		usageLimit bool
		busy       bool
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
			name:   "server error",
			status: http.StatusInternalServerError,
			body:   `{"error": {"code": "server_error", "message": "Internal error.", "param": null}}`,
			want: Error{
				HTTPStatus: http.StatusInternalServerError, Code: "server_error",
				Message: "Internal error.", RequestID: testRequestID,
			},
			busy: true,
		},
		{
			name:   "rate limit",
			status: http.StatusTooManyRequests,
			body:   `{"error": {"code": "rate_limit_exceeded", "message": "Slow down.", "param": null}}`,
			want: Error{
				HTTPStatus: http.StatusTooManyRequests, Code: "rate_limit_exceeded",
				Message: "Slow down.", RequestID: testRequestID,
			},
			busy: true,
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

			var deltas []model.TextDelta
			msg, err := c.Turn(t.Context(), ask("Capital of France?"), collect(&deltas))
			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v, want an *Error", err)
			}
			if *apiErr != tt.want {
				t.Errorf("err = %+v, want %+v", *apiErr, tt.want)
			}
			if errors.Is(err, model.ErrUsageLimit) != tt.usageLimit || errors.Is(err, model.ErrBusy) != tt.busy {
				t.Errorf("errors.Is(err, ErrUsageLimit) = %v, errors.Is(err, ErrBusy) = %v; want %v, %v",
					errors.Is(err, model.ErrUsageLimit), errors.Is(err, model.ErrBusy), tt.usageLimit, tt.busy)
			}
			if msg.Role != model.RoleAssistant || msg.StopReason != model.StopError || msg.Model != "gpt-test" || len(msg.Content) != 0 || len(deltas) != 0 {
				t.Errorf("message = %+v after deltas %v, want an empty assistant message from gpt-test stopped by an error", msg, deltas)
			}
		})
	}
}

func TestTurnAborted(t *testing.T) {
	head, err := os.ReadFile(filepath.Join("testdata", "interrupted.sse"))
	if err != nil {
		t.Fatal(err)
	}
	c, _ := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write(head)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	msg, err := c.Turn(ctx, ask("Capital of France?"), func(model.TextDelta) error {
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if msg.StopReason != model.StopAborted || msg.Text() != "Par" {
		t.Errorf("message = %+v, want an aborted message holding %q", msg, "Par")
	}
}

func TestTurnAbortedWithAnswerBuffered(t *testing.T) {
	c, _ := newFake(t, stream(t, "completed.sse"))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var deltas []model.TextDelta
	msg, err := c.Turn(ctx, ask("Capital of France?"), func(d model.TextDelta) error {
		deltas = append(deltas, d)
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if len(deltas) != 1 || msg.StopReason != model.StopAborted || msg.Text() != "Par" {
		t.Errorf("message = %+v after deltas %v, want an aborted message holding only %q", msg, deltas, "Par")
	}
}

func TestTurnGivesUpOnSilence(t *testing.T) {
	head, err := os.ReadFile(filepath.Join("testdata", "interrupted.sse"))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		sent []byte
		text string
	}{
		{name: "before the response", text: ""},
		{name: "mid-stream", sent: head, text: "Par"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newFake(t, func(w http.ResponseWriter, r *http.Request) {
				if tt.sent != nil {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Write(tt.sent)
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			})
			c.idle = 50 * time.Millisecond

			msg, err := c.Turn(t.Context(), ask("Capital of France?"), nil)
			if !errors.Is(err, model.ErrBrokenStream) {
				t.Errorf("err = %v, want it to match ErrBrokenStream", err)
			}
			if msg.StopReason != model.StopError || msg.Text() != tt.text {
				t.Errorf("message = %+v, want a message stopped by an error holding %q", msg, tt.text)
			}
		})
	}
}

func TestTurnWaitsOutASlowStream(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "completed.sse"))
	if err != nil {
		t.Fatal(err)
	}
	const idle = 100 * time.Millisecond
	c, _ := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for ev := range bytes.SplitAfterSeq(data, []byte("\n\n")) {
			time.Sleep(idle / 3)
			w.Write(ev)
			w.(http.Flusher).Flush()
		}
	})
	c.idle = idle

	start := time.Now()
	msg, err := c.Turn(t.Context(), ask("Capital of France?"), nil)
	if err != nil {
		t.Fatalf("Turn failed: %v", err)
	}
	if took := time.Since(start); took <= idle {
		t.Fatalf("the answer took %s, want longer than idle (%s) for the test to mean anything", took, idle)
	}
	if msg.StopReason != model.Stop || msg.Text() != "Paris." {
		t.Errorf("message = %+v, want the whole answer", msg)
	}
}

func TestTurnStopsWhenOnTextFails(t *testing.T) {
	c, _ := newFake(t, stream(t, "completed.sse"))
	errFull := errors.New("disk full")

	calls := 0
	msg, err := c.Turn(t.Context(), ask("Capital of France?"), func(model.TextDelta) error {
		calls++
		return errFull
	})
	if !errors.Is(err, errFull) || errors.Is(err, model.ErrBrokenStream) {
		t.Errorf("err = %v, want it to wrap onText's error and not be a broken stream", err)
	}
	if calls != 1 {
		t.Errorf("onText called %d times, want 1", calls)
	}
	if msg.StopReason != model.StopError || msg.Text() != "Par" {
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
	if msg.Role != model.RoleAssistant || msg.StopReason != model.StopError {
		t.Errorf("message = %+v, want an assistant message stopped by an error", msg)
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("server got %d requests, want none", n)
	}
}

func call(id string) model.ToolCall { return model.ToolCall{ID: id, Name: "read", Arguments: "{}"} }

func calling(calls ...model.ToolCall) model.Message {
	m := model.Message{Role: model.RoleAssistant, StopReason: model.Stop, Model: "gpt-test"}
	for _, c := range calls {
		m.Content = append(m.Content, c)
	}
	return m
}

func TestTurnRefusesBadHistory(t *testing.T) {
	tests := map[string][]model.HistoryMessage{
		"no messages":                  nil,
		"unknown role":                 {model.Message{Role: "system", Content: []model.Part{model.Text{Text: "Be terse."}}}},
		"assistant without a stop":     {model.UserText("Hi"), model.Message{Role: model.RoleAssistant, Content: []model.Part{model.Text{Text: "Hello"}}, Model: "gpt-test"}},
		"assistant without a model":    {model.UserText("Hi"), model.Message{Role: model.RoleAssistant, Content: []model.Part{model.Text{Text: "Hello"}}, StopReason: model.Stop}},
		"user with a stop reason":      {model.Message{Role: model.RoleUser, Content: []model.Part{model.Text{Text: "Hi"}}, StopReason: model.Stop}},
		"user with a model":            {model.Message{Role: model.RoleUser, Content: []model.Part{model.Text{Text: "Hi"}}, Model: "gpt-test"}},
		"assistant with a sent time":   {model.UserText("Hi"), model.Message{Role: model.RoleAssistant, Content: []model.Part{model.Text{Text: "Hello"}}, StopReason: model.Stop, Model: "gpt-test", Sent: time.Unix(1, 0)}},
		"nil part":                     {model.Message{Role: model.RoleUser, Content: []model.Part{nil}}},
		"user text with opaque data":   {model.Message{Role: model.RoleUser, Content: []model.Part{model.Text{Text: "Hi", Opaque: `{"v":1,"id":"msg_1"}`}}}},
		"assistant with broken opaque": {model.UserText("Hi"), model.Message{Role: model.RoleAssistant, Content: []model.Part{model.Text{Text: "Hello", Opaque: "{"}}, StopReason: model.Stop, Model: "gpt-test"}},
		"user with a tool call":        {model.Message{Role: model.RoleUser, Content: []model.Part{call("c1")}}},
		"tool call without an ID":      {model.UserText("Hi"), calling(model.ToolCall{Name: "read"})},
		"tool call without a result":   {model.UserText("Hi"), calling(call("c1")), model.UserText("Go on")},
		"history ends on a tool call":  {model.UserText("Hi"), calling(call("c1"))},
		"result answering no call":     {model.UserText("Hi"), model.ToolResultMessage{CallID: "c1", Text: "x"}},
		"results out of order":         {model.UserText("Hi"), calling(call("c1"), call("c2")), model.ToolResultMessage{CallID: "c2"}, model.ToolResultMessage{CallID: "c1"}},
		"a result too many":            {model.UserText("Hi"), calling(call("c1")), model.ToolResultMessage{CallID: "c1"}, model.ToolResultMessage{CallID: "c1"}},
	}
	for name, history := range tests {
		t.Run(name, func(t *testing.T) {
			c, f := newFake(t, stream(t, "completed.sse"))

			_, err := c.Turn(t.Context(), model.Request{Model: "gpt-test", Messages: history}, nil)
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

func TestContextWindow(t *testing.T) {
	c, f := newFake(t, reply(http.StatusOK, `{"models": [
		{"slug": "gpt-a", "visibility": "list", "context_window": 500000},
		{"slug": "gpt-b", "visibility": "list"}
	]}`))

	for _, tt := range []struct {
		slug string
		want int
	}{{"gpt-a", 500000}, {"gpt-b", 272000}} {
		got, err := c.ContextWindow(t.Context(), tt.slug)
		if err != nil || got != tt.want {
			t.Errorf("ContextWindow(%q) = %d, %v; want %d", tt.slug, got, err, tt.want)
		}
	}
	if _, err := c.ContextWindow(t.Context(), "gpt-gone"); err == nil {
		t.Error("ContextWindow of a model the list lacks returned no error")
	}
	if n := len(f.requests()); n != 1 {
		t.Errorf("sent %d requests for the model list, want 1", n)
	}
}

// The list offers ultra, which plan usage answers with HTTP 400.
func TestEfforts(t *testing.T) {
	c, f := newFake(t, reply(http.StatusOK, `{"models": [
		{"slug": "gpt-a", "visibility": "list", "supported_reasoning_levels": [
			{"effort": "medium", "description": "Balanced"},
			{"effort": "low", "description": "Fast"},
			{"effort": "ultra", "description": "Maximum reasoning with automatic task delegation"}
		]},
		{"slug": "gpt-b", "visibility": "list"}
	]}`))

	got, err := c.Efforts(t.Context(), "gpt-a")
	if want := []model.Effort{"medium", "low"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("Efforts(gpt-a) = %v, %v; want %v", got, err, want)
	}
	if got, err := c.Efforts(t.Context(), "gpt-b"); err != nil || len(got) != 0 {
		t.Errorf("Efforts(gpt-b) = %v, %v; want none", got, err)
	}
	if _, err := c.Efforts(t.Context(), "gpt-gone"); err == nil {
		t.Error("Efforts of a model the list lacks returned no error")
	}
	if _, err := c.ContextWindow(t.Context(), "gpt-a"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.requests()); n != 1 {
		t.Errorf("sent %d requests for the model list, want 1", n)
	}
}

func TestErrorMessage(t *testing.T) {
	err := &Error{HTTPStatus: 429, Code: "subscription_sharing_usage_limit_exceeded", Message: "Usage limit reached.", RequestID: "req_1"}
	got := err.Error()
	for _, want := range []string{"429", "subscription_sharing_usage_limit_exceeded", "Usage limit reached.", "req_1"} {
		if !strings.Contains(got, want) {
			t.Errorf("Error() = %q, missing %q", got, want)
		}
	}
}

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
