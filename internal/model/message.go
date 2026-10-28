// Package model talks to the model through the user's ChatGPT plan. It speaks
// Iona's own message types; Responses API JSON never leaves the package
// (ADR-0002).
package model

import (
	"errors"
	"fmt"
	"strings"
)

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// StopReason is how an assistant message ended.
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
	// only meaningful to the model that wrote it: thinking and tool calls
	// (M4, M5) go back only to the same model.
	Model string // empty for user messages
}

// Part is one piece of a message's content. Only this package defines parts;
// thinking and tool calls arrive in later milestones.
type Part interface{ part() }

// Text is a run of text. Opaque holds data OpenAI needs back unchanged on the
// next request: store it with the text and never read it.
type Text struct {
	Text   string
	Opaque string
}

func (Text) part() {}

// UserText returns a user message holding s.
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

// check reports why history could not have come from Iona, or nil. Turn
// calls it before sending anything, so a bad history never spends plan usage.
func check(history []Message) error {
	if len(history) == 0 {
		return errors.New("no messages to send")
	}
	for i, m := range history {
		if err := checkMessage(m); err != nil {
			return fmt.Errorf("message %d: %w", i, err)
		}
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
		default:
			return fmt.Errorf("part %d: unknown part %T", j, p)
		}
	}
	return nil
}
