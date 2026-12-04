package model

import (
	"encoding/json"
	"errors"
	"time"
)

type Request struct {
	Model        string
	Instructions string
	Messages     []HistoryMessage // the whole history, read-only during the turn
	Tools        []ToolSpec

	// Now is when the request is built. It goes after the last message when
	// that is a user message. Zero sends no time.
	Now time.Time
}

// Parameters is a JSON schema for the arguments in strict form: every
// property required, none added, and an optional one typed as nullable.
type ToolSpec struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// TextDelta is text that arrived for the assistant message: Part is its
// index in the returned Message.Content.
type TextDelta struct {
	Part int
	Text string
}

// A model client wraps its failures in these errors, so the harness can
// tell which ones may pass when it asks again. A client wraps none of them
// around an error that onText returned.
var (
	// ErrBrokenStream matches a stream that broke, ended early, went silent
	// or could not be parsed before the response ended. The server said
	// nothing about why, so asking again may work.
	ErrBrokenStream = errors.New("broken stream")

	// ErrBusy matches a failure the server reported that may pass after a
	// wait: the server failed, or it asked the client to slow down.
	ErrBusy = errors.New("model server busy")

	// ErrUsageLimit matches a failure that means the user's usage ran out.
	// It does not pass after a few seconds.
	ErrUsageLimit = errors.New("usage limit reached")

	// ErrContextOverflow matches a request the model refused because it
	// does not fit in the context window. The same request fails again.
	ErrContextOverflow = errors.New("request exceeds the context window")
)
