package appserver

import (
	"encoding/json"
	"time"

	"github.com/avienor/iona/internal/durable"
	"github.com/avienor/iona/internal/model"
)

// The frames of ADR-0018. Each is one JSON object in one WebSocket text
// message. The app sends requests; Iona answers each with a response that
// carries its ID, and sends run and text frames as the conversation goes on.

type request struct {
	ID     string          `json:"id"`
	Method string          `json:"method"` // send or abort
	Params json.RawMessage `json:"params,omitempty"`
}

type response struct {
	ID     string    `json:"id"`
	Result *struct{} `json:"result,omitempty"`
	Error  string    `json:"error,omitempty"`
}

// sendParams is a message from the owner. The app sends it again with the
// same key until a response confirms it, and the conversation stores it
// once (ADR-0009).
type sendParams struct {
	Key  string    `json:"key"`
	Text string    `json:"text"`
	Sent time.Time `json:"sent"` // when the owner wrote it; zero means now
}

// runFrame replaces run Run.Ordinal in the app's view.
type runFrame struct {
	Event string  `json:"event"` // "run"
	Run   runView `json:"run"`
}

// textFrame appends Text to part Part of the answer row of run Run with the
// same Turn and Attempt.
type textFrame struct {
	Event   string `json:"event"` // "text"
	Run     int    `json:"run"`
	Turn    int    `json:"turn"`
	Attempt int    `json:"attempt"`
	Part    int    `json:"part"`
	Text    string `json:"text"`
}

// runView is a run as the app shows it.
type runView struct {
	Ordinal int    `json:"ordinal"`
	Stop    string `json:"stop"`              // how it ended; empty while it goes on
	Failure string `json:"failure,omitempty"` // why it ended with error
	Rows    []row  `json:"rows"`
}

// row is one line of a run on the app's screen. Type says which of the
// fields below it has.
type row struct {
	Type string `json:"type"` // input, answer or call

	// An input: Key, Text, Sent, and State: joined, waiting or dropped.
	Key   string     `json:"key,omitempty"`
	Text  string     `json:"text,omitempty"`
	Sent  *time.Time `json:"sent,omitempty"`
	State string     `json:"state,omitempty"`

	// An answer: the last attempt of turn Turn, the Attempt-th of that
	// turn, with its text by part number, and why it failed if it did.
	Turn    int      `json:"turn,omitempty"`
	Attempt int      `json:"attempt,omitempty"`
	Parts   []string `json:"parts,omitempty"`
	Failure string   `json:"failure,omitempty"`

	// A call, with the result the model read once it has one.
	Call      string      `json:"call,omitempty"`
	Name      string      `json:"name,omitempty"`
	Arguments string      `json:"arguments,omitempty"`
	Result    *callResult `json:"result,omitempty"`
}

type callResult struct {
	Text  string `json:"text"`
	Error bool   `json:"error,omitempty"`
}

// view returns r as the app shows it: each turn's inputs, its last
// attempt's answer and its calls, then the inputs that wait or were never
// sent.
func view(r durable.Run) runView {
	v := runView{Ordinal: r.Ordinal, Stop: string(r.StopReason), Rows: []row{}}
	if r.StopReason == model.StopError {
		v.Failure, _ = r.Failed()
	}
	for i, t := range r.Turns {
		v.Rows = appendInputs(v.Rows, t.Inputs, "joined")
		last := t.Attempts[len(t.Attempts)-1]
		v.Rows = append(v.Rows, row{Type: "answer", Turn: i + 1, Attempt: len(t.Attempts), Parts: parts(last.Answer), Failure: last.Failure})
		for _, c := range t.Calls {
			cr := row{Type: "call", Call: c.Call.ID, Name: c.Call.Name, Arguments: c.Call.Arguments}
			if c.Result != nil {
				cr.Result = &callResult{Text: c.Result.Text, Error: c.Result.IsError}
			}
			v.Rows = append(v.Rows, cr)
		}
	}
	v.Rows = appendInputs(v.Rows, r.Waiting, "waiting")
	v.Rows = appendInputs(v.Rows, r.Dropped, "dropped")
	return v
}

func appendInputs(rows []row, ins []durable.Input, state string) []row {
	for _, in := range ins {
		rows = append(rows, row{Type: "input", Key: in.Key, Text: in.Text, Sent: &in.Sent, State: state})
	}
	return rows
}

// parts returns the text of each part of msg by part number, with "" for a
// part that is a tool call.
func parts(msg model.Message) []string {
	out := make([]string, len(msg.Content))
	for i, p := range msg.Content {
		if t, ok := p.(model.Text); ok {
			out[i] = t.Text
		}
	}
	return out
}
