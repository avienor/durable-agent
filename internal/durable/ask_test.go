package durable

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/avienor/iona/internal/model"
)

func assistant(slug string, reason model.StopReason, parts ...model.Text) model.Message {
	msg := model.Message{Role: model.RoleAssistant, Model: slug, StopReason: reason}
	for _, p := range parts {
		msg.Content = append(msg.Content, p)
	}
	return msg
}

// A follow-up sends the whole conversation, with each answer as it was
// stored: its text and the opaque data OpenAI needs back.
func TestAskContinuesConversation(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa"), text(0, "ris"), text(1, "!")}, opaque: []string{"o0", "o1"}},
		{deltas: []model.TextDelta{text(0, "Berlin")}},
	}}
	h := open(t, m)

	var shown strings.Builder
	out := Output{Text: func(d model.TextDelta) error { shown.WriteString(d.Text); return nil }}
	id, err := h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, out)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if id == (ID{}) {
		t.Fatal("Ask returned the zero ID for a new conversation")
	}
	if _, err := h.Ask(t.Context(), Question{Conversation: id, Text: "And Germany?", Model: "gpt-b"}, out); err != nil {
		t.Fatalf("Ask -c: %v", err)
	}

	if shown.String() != "Paris!Berlin" {
		t.Errorf("shown %q, want %q", shown.String(), "Paris!Berlin")
	}
	want := []model.HistoryMessage{
		model.UserText("Capital of France?"),
		assistant("gpt-a", model.Stop, model.Text{Text: "Paris", Opaque: "o0"}, model.Text{Text: "!", Opaque: "o1"}),
		model.UserText("And Germany?"),
	}
	if got := m.requests[1]; got.Model != "gpt-b" || !reflect.DeepEqual(got.Messages, want) {
		t.Errorf("second request = %+v,\nwant model gpt-b and messages %+v", got, want)
	}
}

// Each delta is in the database before the caller is given it.
func TestAskCommitsBeforeShowing(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "Pa"), text(0, "ris")}}}}
	h := open(t, m)

	var shown string
	_, err := h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, Output{
		Text: func(d model.TextDelta) error {
			shown += d.Text
			var stored string
			err := h.db.QueryRow(`SELECT COALESCE(group_concat(text, ''), '') FROM (SELECT text FROM deltas ORDER BY seq)`).Scan(&stored)
			if err != nil {
				return err
			}
			if stored != shown {
				t.Errorf("when %q was shown, the database held %q", shown, stored)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
}

func TestAskUnknownConversation(t *testing.T) {
	h := open(t, &fakeModel{})
	id := newID()

	_, err := h.Ask(t.Context(), Question{Conversation: id, Text: "Hello?", Model: "gpt-a"}, Output{})
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), id.String()) {
		t.Errorf("err = %v, want ErrNotFound naming %s", err, id)
	}
}

// An answer that did not finish still ends its run, and the next question
// sends it back as it was cut off.
func TestAskKeepsCutOffAnswer(t *testing.T) {
	refused := &model.Error{HTTPStatus: 400, Code: "invalid_request"}
	tests := []struct {
		name   string
		reason model.StopReason
		err    error
	}{
		{name: "error", reason: model.StopError, err: refused},
		{name: "aborted", reason: model.StopAborted, err: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &fakeModel{replies: []fakeReply{
				{deltas: []model.TextDelta{text(0, "Par")}, reason: tt.reason, err: tt.err},
				{deltas: []model.TextDelta{text(0, "Berlin")}},
			}}
			h := open(t, m)

			id, err := h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, Output{})
			if !errors.Is(err, tt.err) {
				t.Fatalf("Ask err = %v, want %v", err, tt.err)
			}
			if _, err := h.Ask(t.Context(), Question{Conversation: id, Text: "And Germany?", Model: "gpt-a"}, Output{}); err != nil {
				t.Fatalf("Ask -c after the cut-off answer: %v", err)
			}
			if got, want := m.requests[1].Messages[1], assistant("gpt-a", tt.reason, model.Text{Text: "Par"}); !reflect.DeepEqual(got, want) {
				t.Errorf("history holds %+v, want %+v", got, want)
			}
		})
	}
}

// When the caller cannot show text, the run ends with that error, and the
// conversation can go on.
func TestAskStopsWhenOutputFails(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa"), text(0, "ris")}},
		{deltas: []model.TextDelta{text(0, "Berlin")}},
	}}
	h := open(t, m)
	errClosed := errors.New("stdout closed")

	id, err := h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, Output{
		Text: func(model.TextDelta) error { return errClosed },
	})
	if !errors.Is(err, errClosed) {
		t.Fatalf("Ask err = %v, want the output's error", err)
	}
	if _, err := h.Ask(t.Context(), Question{Conversation: id, Text: "And Germany?", Model: "gpt-a"}, Output{}); err != nil {
		t.Fatalf("Ask -c after the failed output: %v", err)
	}
	if got, want := m.requests[1].Messages[1], assistant("gpt-a", model.StopError, model.Text{Text: "Pa"}); !reflect.DeepEqual(got, want) {
		t.Errorf("history holds %+v, want the stored delta only: %+v", got, want)
	}
}
