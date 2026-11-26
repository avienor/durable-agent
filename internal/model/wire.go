package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// This file holds the Responses API's JSON. Nothing in it is exported: the
// rest of Iona sees only the types in message.go (ADR-0002).

// wireRequest is the body of POST /responses. It lists every field Iona
// sends; the plan-usage docs reject several others, so there is no way to
// add one from outside.
type wireRequest struct {
	Model        string     `json:"model"`
	Instructions string     `json:"instructions,omitempty"`
	Input        []any      `json:"input"`
	Tools        []wireTool `json:"tools,omitempty"`
	Store        bool       `json:"store"` // always false: OpenAI keeps nothing
	Stream       bool       `json:"stream"`
}

type wireTool struct {
	Type        string          `json:"type"` // "function"
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      bool            `json:"strict"`
}

type functionCall struct {
	Type      string `json:"type"` // "function_call"
	ID        string `json:"id,omitempty"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Status    string `json:"status"`
}

type functionCallOutput struct {
	Type   string `json:"type"` // "function_call_output"
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

type inputMessage struct {
	Type    string `json:"type"` // "message"
	Role    Role   `json:"role"`
	ID      string `json:"id,omitempty"`
	Phase   string `json:"phase,omitempty"`
	Status  string `json:"status,omitempty"`
	Content any    `json:"content"`
}

type inputText struct {
	Type string `json:"type"` // "input_text"
	Text string `json:"text"`
}

type outputText struct {
	Type        string `json:"type"` // "output_text"
	Text        string `json:"text"`
	Annotations []any  `json:"annotations"`
}

// encodeRequest turns req into the body of POST /responses. Every message
// goes into input, since store:false means OpenAI remembers no earlier turn.
func encodeRequest(req Request) ([]byte, error) {
	if req.Model == "" {
		return nil, errors.New("no model")
	}
	if err := check(req.Messages); err != nil {
		return nil, err
	}

	input := []any{}
	for i, h := range req.Messages {
		switch m := h.(type) {
		case Message:
			var now time.Time
			if i == len(req.Messages)-1 {
				now = req.Now // only the end of the history changes from one request to the next
			}
			input = append(input, encodeMessage(m, now)...)
		case ToolResultMessage:
			input = append(input, functionCallOutput{Type: "function_call_output", CallID: m.CallID, Output: m.Text})
		}
	}
	var tools []wireTool
	for _, t := range req.Tools {
		// Strict: the live check used it, and it makes the model's arguments
		// match the schema.
		tools = append(tools, wireTool{Type: "function", Name: t.Name, Description: t.Description, Parameters: t.Parameters, Strict: true})
	}
	return json.Marshal(wireRequest{
		Model:        req.Model,
		Instructions: req.Instructions,
		Input:        input,
		Tools:        tools,
		Store:        false,
		Stream:       true,
	})
}

// timeLayout is how a time reads to the model.
const timeLayout = "2006-01-02 Mon 15:04 -07:00"

// encodeMessage turns a checked message into input items. A user message is
// one item: its sent time, its text, and now when now is not zero. An
// assistant message is one item per part, because each part came from its
// own output item and goes back as that item.
func encodeMessage(m Message, now time.Time) []any {
	if m.Role == RoleUser {
		content := make([]inputText, 0, len(m.Content)+2)
		if !m.Sent.IsZero() {
			content = append(content, inputText{Type: "input_text", Text: m.Sent.Format(timeLayout)})
		}
		for _, p := range m.Content {
			content = append(content, inputText{Type: "input_text", Text: p.(Text).Text})
		}
		if !now.IsZero() {
			content = append(content, inputText{Type: "input_text", Text: "Now: " + now.Format(timeLayout)})
		}
		return []any{inputMessage{Type: "message", Role: RoleUser, Content: content}}
	}

	items := make([]any, 0, len(m.Content))
	for _, p := range m.Content {
		if c, ok := p.(ToolCall); ok {
			o, _ := parseOpaque(c.Opaque) // checked; the API takes a call without its item ID
			items = append(items, functionCall{
				Type: "function_call", ID: o.ID, CallID: c.ID, Name: c.Name, Arguments: c.Arguments, Status: "completed",
			})
			continue
		}
		t := p.(Text)
		o, err := parseOpaque(t.Opaque)
		if err != nil || o.ID == "" {
			// Text that never got its output item, such as an answer cut off
			// mid-stream, goes back as plain assistant text.
			items = append(items, inputMessage{Type: "message", Role: RoleAssistant, Content: t.Text})
			continue
		}
		items = append(items, inputMessage{
			Type: "message", Role: RoleAssistant, ID: o.ID, Phase: o.Phase, Status: "completed",
			Content: []outputText{{Type: "output_text", Text: t.Text, Annotations: []any{}}},
		})
	}
	return items
}

// opaque is what Text.Opaque and ToolCall.Opaque hold: the output item the
// part came from. pi keeps the same two fields: the phase tells the model
// whether text was commentary or its final answer. A tool call has no phase.
type opaque struct {
	V     int    `json:"v"`
	ID    string `json:"id"`
	Phase string `json:"phase,omitempty"`
}

func encodeOpaque(id, phase string) string {
	if id == "" {
		return ""
	}
	data, _ := json.Marshal(opaque{V: 1, ID: id, Phase: phase}) // cannot fail
	return string(data)
}

// parseOpaque reads s, written by encodeOpaque. An empty s is no data.
func parseOpaque(s string) (opaque, error) {
	if s == "" {
		return opaque{}, nil
	}
	var o opaque
	if err := json.Unmarshal([]byte(s), &o); err != nil || o.V != 1 || o.ID == "" {
		return opaque{}, fmt.Errorf("opaque data %q was not written by this version of Iona", s)
	}
	return o, nil
}

// requestID returns the ID the server gave the request. Plan-usage requests
// carry it in X-Oai-Request-Id (seen on the live API; the docs name no
// header); X-Request-Id is where the rest of the OpenAI API puts it.
func requestID(h http.Header) string {
	if id := h.Get("X-Oai-Request-Id"); id != "" {
		return id
	}
	return h.Get("X-Request-Id")
}

// wireError is the error object of a Responses error, before or during the
// stream.
type wireError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Param   string `json:"param"` // null decodes to ""
}

// refused reads the body of a response whose status is not 2xx. The body is
// either {"error": {...}} or, from the plan-usage admission layer,
// {"detail": "..."}; anything else becomes the message as it is.
func refused(resp *http.Response) *Error {
	e := &Error{HTTPStatus: resp.StatusCode, RequestID: requestID(resp.Header)}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	var body struct {
		Error  *wireError `json:"error"`
		Detail string     `json:"detail"`
	}
	switch {
	case json.Unmarshal(data, &body) != nil:
		e.Message = strings.TrimSpace(string(data))
	case body.Error != nil:
		e.Code, e.Message, e.Param = body.Error.Code, body.Error.Message, body.Error.Param
	default:
		e.Message = body.Detail
	}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	return e
}
