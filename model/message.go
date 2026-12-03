// Package model holds Iona's own message types, which the harness stores
// and a model client speaks (ADR-0002), and the errors a client wraps its
// failures in.
package model

import (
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
	Stop        StopReason = "stop"    // the model finished the answer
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

	// Text is all the model reads, so an error result says it is one in its
	// text. IsError records that it is one.
	Text    string
	IsError bool
}

func (ToolResultMessage) historyMessage() {}

// Part is one piece of a message's content: a Text or a ToolCall value.
// Only this package defines parts.
type Part interface{ part() }

// Text is a run of text. Opaque holds data the model client that wrote it
// needs back unchanged on the next request: store it with the text and
// never read it.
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
	Opaque    string // what the model client needs back unchanged; never read it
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
