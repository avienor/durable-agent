package durable

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/avienor/iona/internal/model"
)

// askCrashing asks a question whose answer crashes the process, and returns
// the new conversation's ID.
func askCrashing(t *testing.T, h *Harness) ID {
	t.Helper()
	var id ID
	crash(t, func() {
		h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, Output{
			Begin: func(got ID, _ int) error { id = got; return nil },
		})
	})
	return id
}

// A run a crash cut off is finished by Resume. The cut-off attempt is kept,
// failed as interrupted, and the next one starts after its backoff.
func TestResumeAfterCrash(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa")}, crash: true},
		{deltas: []model.TextDelta{text(0, "Paris")}},
	}}
	h := open(t, m)
	c := useClock(h)
	id := askCrashing(t, h)

	var begun []int
	found, err := h.Resume(t.Context(), id, Output{Begin: func(_ ID, n int) error { begun = append(begun, n); return nil }})
	if !found || err != nil {
		t.Fatalf("Resume = %v, %v; want true, nil", found, err)
	}
	if !slices.Equal(begun, []int{2}) || !slices.Equal(c.slept, []time.Duration{time.Second}) {
		t.Errorf("began attempts %v after waiting %v, want attempt 2 after 1s", begun, c.slept)
	}

	conv, err := h.Read(id)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(conv.Runs) != 1 || len(conv.Runs[0].Turns[0].Attempts) != 2 {
		t.Fatalf("Read = %+v, want one run with two attempts", conv)
	}
	cut, last := conv.Runs[0].Turns[0].Attempts[0], conv.Runs[0].Turns[0].Attempts[1]
	if cut.Answer.Text() != "Pa" || cut.Answer.StopReason != model.StopError || !strings.HasPrefix(cut.Failure, "interrupted") {
		t.Errorf("first attempt = %+v, want %q failed as interrupted", cut, "Pa")
	}
	if last.Answer.Text() != "Paris" || last.Answer.StopReason != model.Stop {
		t.Errorf("second attempt = %+v, want %q that stopped", last, "Paris")
	}
	if answer, ok := conv.Runs[0].Answer(); !ok || answer.Text() != "Paris" {
		t.Errorf("Answer() = %+v, %v; want %q", answer, ok, "Paris")
	}
}

// A process that died while it waited to retry left the retry time stored:
// Resume waits only for what is left of it.
func TestResumeWaitsOnlyWhatIsLeft(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{reason: model.StopError, err: errBroken},
		{deltas: []model.TextDelta{text(0, "Paris")}},
	}}
	h := open(t, m)
	c := useClock(h)
	record, dying := h.sleep, true
	h.sleep = func(ctx context.Context, d time.Duration) error {
		if dying {
			c.t = c.t.Add(300 * time.Millisecond)
			panic("crash during the backoff")
		}
		return record(ctx, d)
	}
	id := askCrashing(t, h)

	dying = false
	if found, err := h.Resume(t.Context(), id, Output{}); !found || err != nil {
		t.Fatalf("Resume = %v, %v; want true, nil", found, err)
	}
	if want := []time.Duration{700 * time.Millisecond}; !slices.Equal(c.slept, want) {
		t.Errorf("waited %v, want %v", c.slept, want)
	}
	if len(m.requests) != 2 {
		t.Errorf("sent %d requests, want 2", len(m.requests))
	}
}

// A Resume cancelled after the retry time has passed still ends the run as
// aborted: it does not start an attempt, and the cut-off answer stays the
// run's answer.
func TestResumeCancelledAfterBackoff(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa")}, reason: model.StopError, err: errBroken},
		{deltas: []model.TextDelta{text(0, "Paris")}},
	}}
	h := open(t, m)
	c := useClock(h)
	h.sleep = func(context.Context, time.Duration) error {
		c.t = c.t.Add(time.Hour)
		panic("crash during the backoff")
	}
	id := askCrashing(t, h)

	h.sleep = sleep
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if found, err := h.Resume(ctx, id, Output{}); !found || !errors.Is(err, context.Canceled) {
		t.Fatalf("Resume = %v, %v; want true and the cancel", found, err)
	}
	if len(m.requests) != 1 {
		t.Errorf("sent %d requests, want only the first attempt's", len(m.requests))
	}
	conv, err := h.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if answer, ok := conv.Runs[0].Answer(); !ok || answer.StopReason != model.StopAborted || answer.Text() != "Pa" {
		t.Errorf("Answer() = %+v, %v; want the cut-off %q, aborted", answer, ok, "Pa")
	}
}

// Five crashes in a row use up the turn's attempts: the fifth Resume ends
// the run with an error, and the conversation can go on.
func TestResumeGivesUpAfterFiveCrashes(t *testing.T) {
	m := &fakeModel{}
	for range 5 {
		m.replies = append(m.replies, fakeReply{crash: true})
	}
	m.replies = append(m.replies, fakeReply{deltas: []model.TextDelta{text(0, "Berlin")}})
	h := open(t, m)
	useClock(h)

	id := askCrashing(t, h)
	for range 4 {
		crash(t, func() { h.Resume(t.Context(), id, Output{}) })
	}
	found, err := h.Resume(t.Context(), id, Output{})
	if !found || !errors.Is(err, errInterrupted) {
		t.Fatalf("fifth Resume = %v, %v; want true and the interruption", found, err)
	}
	if len(m.requests) != 5 {
		t.Errorf("sent %d requests, want 5", len(m.requests))
	}
	if _, err := h.Ask(t.Context(), Question{Conversation: id, Text: "And Germany?", Model: "gpt-a"}, Output{}); err != nil {
		t.Errorf("Ask -c after the run gave up: %v", err)
	}
}

func TestResumeFindsNothing(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Paris")}},
		{deltas: []model.TextDelta{text(0, "Ber")}, reason: model.StopAborted, err: errors.New("canceled")},
	}}
	h := open(t, m)

	finished, _ := h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, Output{})
	aborted, _ := h.Ask(t.Context(), Question{Text: "Capital of Germany?", Model: "gpt-a"}, Output{})
	for name, id := range map[string]ID{"finished": finished, "aborted": aborted} {
		if found, err := h.Resume(t.Context(), id, Output{}); found || err != nil {
			t.Errorf("Resume of the %s run = %v, %v; want false, nil", name, found, err)
		}
	}
	if _, err := h.Resume(t.Context(), newID(), Output{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Resume of an unknown conversation: err = %v, want ErrNotFound", err)
	}
	if _, err := h.Read(newID()); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read of an unknown conversation: err = %v, want ErrNotFound", err)
	}
}

// A conversation a crash cut off takes no new question until it is resumed.
func TestAskAfterCrashNeedsResume(t *testing.T) {
	h := open(t, &fakeModel{replies: []fakeReply{{crash: true}}})
	id := askCrashing(t, h)

	_, err := h.Ask(t.Context(), Question{Conversation: id, Text: "And Germany?", Model: "gpt-a"}, Output{})
	if !errors.Is(err, ErrUnfinishedRun) {
		t.Errorf("err = %v, want ErrUnfinishedRun", err)
	}
}

// While one harness runs a conversation, another one, as another process
// would, finds it busy. Read still works.
func TestConversationBusy(t *testing.T) {
	dir := t.TempDir()
	other, err := Open(dir, &fakeModel{}, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "Paris")}}}}
	h, err := Open(dir, m, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	_, err = h.Ask(t.Context(), Question{Text: "Capital of France?", Model: "gpt-a"}, Output{
		Text: func(model.TextDelta) error {
			// The ID is in the database by now, though Ask has not returned it.
			var id ID
			if err := h.db.QueryRow(`SELECT id FROM conversations`).Scan(&id.s); err != nil {
				return err
			}
			if _, err := other.Resume(t.Context(), id, Output{}); !errors.Is(err, ErrBusy) {
				t.Errorf("Resume from another harness: err = %v, want ErrBusy", err)
			}
			if _, err := other.Ask(t.Context(), Question{Conversation: id, Text: "And Germany?", Model: "gpt-a"}, Output{}); !errors.Is(err, ErrBusy) {
				t.Errorf("Ask -c from another harness: err = %v, want ErrBusy", err)
			}
			if _, err := other.Read(id); err != nil {
				t.Errorf("Read from another harness: %v", err)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
}
