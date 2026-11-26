// Package model talks to the model through the user's ChatGPT plan. It speaks
// Iona's own message types; Responses API JSON never leaves the package
// (ADR-0002).
package model

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

type StopReason string

const (
	Stop        StopReason = "stop"    // the model finished: response.completed
	StopError   StopReason = "error"   // a failure cut it off
	StopAborted StopReason = "aborted" // the caller cancelled the context
)

// Message is one utterance in a conversation. An assistant message always
// has a StopReason and the Model that produced it, and holds whatever
// arrived even when it did not finish.
type Message struct {
	Role       Role
	Content    []Part
	StopReason StopReason // empty for user messages

	// Model is the slug of the model asked for the message. Opaque data is
	// only meaningful to the model that wrote it.
	Model string // empty for user messages

	// Sent is when the user wrote the message, in the time zone the model
	// is told it in. Zero for assistant messages.
	Sent time.Time
}

// HistoryMessage is one entry in the history a request sends: a Message or
// a ToolResultMessage. Nothing outside this package implements it.
type HistoryMessage interface{ historyMessage() }

func (Message) historyMessage() {}

// ToolResultMessage answers one tool call. In history, an assistant
// message's tool calls are followed at once by their results, in the order
// of the calls. It is a type of its own rather than a Message with a third
// role, because a result has no stop reason and no model.
type ToolResultMessage struct {
	CallID string
	Name   string

	// Text is all the model reads. The API has no error flag, so an error
	// result says it is one in its text; IsError is for Iona's own use.
	Text    string
	IsError bool
}

func (ToolResultMessage) historyMessage() {}

// Part is one piece of a message's content. Only this package defines parts.
type Part interface{ part() }

// Text is a run of text. Opaque holds data OpenAI needs back unchanged on the
// next request: store it with the text and never read it.
type Text struct {
	Text   string
	Opaque string
}

func (Text) part() {}

// ToolCall is the model asking to run a tool. Only assistant messages hold
// tool calls.
type ToolCall struct {
	ID        string // the provider's call ID, which the result names
	Name      string
	Arguments string // JSON, as the model wrote it
	Opaque    string // what OpenAI needs back unchanged; never read it
}

func (ToolCall) part() {}

func UserText(s string) Message {
	return Message{Role: RoleUser, Content: []Part{Text{Text: s}}}
}

// Text returns the message's text parts joined.
func (m Message) Text() string {
	var b strings.Builder
	for _, p := range m.Content {
		if t, ok := p.(Text); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

// ToolCalls returns the message's tool calls, in order.
func (m Message) ToolCalls() []ToolCall {
	var calls []ToolCall
	for _, p := range m.Content {
		if c, ok := p.(ToolCall); ok {
			calls = append(calls, c)
		}
	}
	return calls
}

// check reports why history could not have come from Iona, or nil. Turn
// calls it before sending anything, so a bad history never spends plan usage.
func check(history []HistoryMessage) error {
	if len(history) == 0 {
		return errors.New("no messages to send")
	}
	// waiting holds the calls of the last assistant message that have no
	// result yet. Their results must come next, in order.
	var waiting []ToolCall
	for i, h := range history {
		switch m := h.(type) {
		case Message:
			if len(waiting) > 0 {
				return fmt.Errorf("message %d: tool call %s has no result", i, waiting[0].ID)
			}
			if err := checkMessage(m); err != nil {
				return fmt.Errorf("message %d: %w", i, err)
			}
			waiting = m.ToolCalls()
		case ToolResultMessage:
			switch {
			case len(waiting) == 0:
				return fmt.Errorf("message %d: result for %s answers no waiting tool call", i, m.CallID)
			case m.CallID != waiting[0].ID:
				return fmt.Errorf("message %d: result for %s, but the next call waiting is %s", i, m.CallID, waiting[0].ID)
			}
			waiting = waiting[1:]
		default:
			return fmt.Errorf("message %d: unknown message %T", i, h)
		}
	}
	if len(waiting) > 0 {
		return fmt.Errorf("tool call %s has no result", waiting[0].ID)
	}
	return nil
}

func checkMessage(m Message) error {
	switch m.Role {
	case RoleUser:
		if m.StopReason != "" || m.Model != "" {
			return fmt.Errorf("user message has stop reason %q and model %q", m.StopReason, m.Model)
		}
		if len(m.Content) == 0 {
			return errors.New("user message is empty")
		}
	case RoleAssistant:
		switch m.StopReason {
		case Stop, StopError, StopAborted:
		default:
			// An assistant message may be empty (aborted before any text
			// came), but it always says how it ended.
			return fmt.Errorf("assistant message has stop reason %q", m.StopReason)
		}
		if m.Model == "" {
			return errors.New("assistant message does not say which model produced it")
		}
		if !m.Sent.IsZero() {
			return errors.New("assistant message has a sent time")
		}
	default:
		return fmt.Errorf("unknown role %q", m.Role)
	}

	for j, p := range m.Content {
		switch p := p.(type) {
		case Text:
			if p.Opaque == "" {
				continue
			}
			if m.Role == RoleUser {
				return fmt.Errorf("part %d: user text has opaque data", j)
			}
			if _, err := parseOpaque(p.Opaque); err != nil {
				return fmt.Errorf("part %d: %w", j, err)
			}
		case ToolCall:
			if m.Role != RoleAssistant {
				return fmt.Errorf("part %d: a %s message holds a tool call", j, m.Role)
			}
			if p.ID == "" || p.Name == "" {
				return fmt.Errorf("part %d: tool call has ID %q and name %q", j, p.ID, p.Name)
			}
			if _, err := parseOpaque(p.Opaque); err != nil {
				return fmt.Errorf("part %d: %w", j, err)
			}
		default:
			return fmt.Errorf("part %d: unknown part %T", j, p)
		}
	}
	return nil
}
