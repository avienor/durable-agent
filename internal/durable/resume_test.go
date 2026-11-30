package durable

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/avienor/iona/internal/model"
)

// A run a crash cut off goes on when its conversation is opened. The
// cut-off attempt is kept, failed as interrupted, and the next one starts
// after its backoff.
func TestResumeAfterCrash(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa")}, crash: true},
		{deltas: []model.TextDelta{text(0, "Paris")}},
	}}
	h := open(t, m)
	c := useClock(h)
	id := crashRun(t, h, "Capital of France?")

	evs := resume(t, h, id)
	want := []Event{AttemptStarted{Turn: 1, Attempt: 2}, Text{Delta: text(0, "Paris")}, RunAnswered{}}
	if !reflect.DeepEqual(withoutPlaces(evs), want) || !slices.Equal(c.slept, []time.Duration{time.Second}) {
		t.Errorf("resumed with %+v after waiting %v,\nwant %+v after 1s", evs, c.slept, want)
	}

	conv, err := h.Read(id, Window{})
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
// the run waits only for what is left of it.
func TestResumeWaitsOnlyWhatIsLeft(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{reason: model.StopError, err: errBroken},
		{deltas: []model.TextDelta{text(0, "Paris")}},
	}}
	h := open(t, m)
	c := useClock(h)
	record, dying := h.sleep, true
	h.sleep = func(ctx context.Context, d time.Duration, wake <-chan struct{}) (bool, error) {
		if dying {
			c.t = c.t.Add(300 * time.Millisecond)
			panic("crash during the backoff")
		}
		return record(ctx, d, wake)
	}
	id := crashRun(t, h, "Capital of France?")

	dying = false
	resume(t, h, id)
	if want := []time.Duration{700 * time.Millisecond}; !slices.Equal(c.slept, want) {
		t.Errorf("waited %v, want %v", c.slept, want)
	}
	if len(m.requests) != 2 {
		t.Errorf("sent %d requests, want 2", len(m.requests))
	}
}

// An abort that comes after the retry time has passed still ends the run as
// aborted: it does not start an attempt, and the cut-off answer stays the
// run's answer.
func TestAbortAfterBackoff(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa")}, reason: model.StopError, err: errBroken},
		{deltas: []model.TextDelta{text(0, "Paris")}},
	}}
	h := open(t, m)
	c := useClock(h)
	h.sleep = func(context.Context, time.Duration, <-chan struct{}) (bool, error) {
		c.t = c.t.Add(time.Hour)
		panic("crash during the backoff")
	}
	id := crashRun(t, h, "Capital of France?")

	h.sleep = sleep
	r, _, err := h.openRun(id)
	if err != nil {
		t.Fatal(err)
	}
	if end, err := h.drive(aborted(t), id, r, quiet()); end != (RunAborted{}) || err != nil {
		t.Fatalf("drive = %+v, %v; want the run aborted", end, err)
	}
	if len(m.requests) != 1 {
		t.Errorf("sent %d requests, want only the first attempt's", len(m.requests))
	}
	conv, err := h.Read(id, Window{})
	if err != nil {
		t.Fatal(err)
	}
	if answer, ok := conv.Runs[0].Answer(); !ok || answer.StopReason != model.StopAborted || answer.Text() != "Pa" {
		t.Errorf("Answer() = %+v, %v; want the cut-off %q, aborted", answer, ok, "Pa")
	}
}

// Five crashes in a row use up the turn's attempts: the fifth resume ends
// the run with an error, and the conversation can go on.
func TestResumeGivesUpAfterFiveCrashes(t *testing.T) {
	m := &fakeModel{}
	for range 5 {
		m.replies = append(m.replies, fakeReply{crash: true})
	}
	m.replies = append(m.replies, fakeReply{deltas: []model.TextDelta{text(0, "Berlin")}})
	h := open(t, m)
	useClock(h)

	id := crashRun(t, h, "Capital of France?")
	for range 4 {
		crashResume(t, h, id)
	}
	evs := resume(t, h, id)
	if f, ok := end(evs).(RunFailed); len(evs) != 1 || !ok || !strings.Contains(f.Failure, "gave up after 5 attempts") {
		t.Fatalf("fifth resume = %+v, want only the run failed after 5 attempts", evs)
	}
	if len(m.requests) != 5 {
		t.Errorf("sent %d requests, want 5", len(m.requests))
	}
	if _, evs := ask(t, h, id, "gpt-a", "And Germany?"); end(evs) != (RunAnswered{}) {
		t.Errorf("follow-up after the run gave up ended with %+v", end(evs))
	}
}

// An input waiting on a run that resuming gives up on is reported as queued,
// with its text, before it is dropped.
func TestResumeGivingUpDropsQueuedInput(t *testing.T) {
	m := &fakeModel{}
	for range 5 {
		m.replies = append(m.replies, fakeReply{crash: true})
	}
	h := open(t, m)
	useClock(h)

	id := crashRun(t, h, "Capital of France?")
	for range 4 {
		crashResume(t, h, id)
	}
	if _, _, err := h.accept(id, Input{Text: "And Spain?"}, "gpt-a"); err != nil {
		t.Fatal(err)
	}
	evs := resume(t, h, id)
	if _, ok := end(evs).(RunFailed); len(evs) != 3 || !ok {
		t.Fatalf("events = %+v; want the input queued and dropped, then the run failed", evs)
	}
	checkEvents(t, evs[:2], []Event{
		InputQueued{Input: InputID{2}, Text: "And Spain?"},
		InputDropped{InputID{2}},
	})
}

// Opening a conversation whose runs have all ended, answered or aborted,
// resumes nothing.
func TestOpenFindsNothingToResume(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Paris")}},
		{deltas: []model.TextDelta{text(0, "Ber")}, reason: model.StopAborted, err: errors.New("canceled")},
	}}
	h := open(t, m)

	finished, _ := ask(t, h, ID{}, "gpt-a", "Capital of France?")
	aborted, _ := ask(t, h, ID{}, "gpt-a", "Capital of Germany?")
	for name, id := range map[string]ID{"finished": finished, "aborted": aborted} {
		c, err := h.Open(id, "")
		if err != nil {
			t.Fatalf("Open of the %s run: %v", name, err)
		}
		if c.Resumed() {
			t.Errorf("Open of the %s run resumed it", name)
		}
		closeConv(t, c)
	}
	if _, err := h.Read(newID(), Window{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read of an unknown conversation: err = %v, want ErrNotFound", err)
	}
}

// While one harness has a conversation open, another one, as another process
// would, finds it busy, until the first closes it. Read still works.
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
	c, err := h.Open(ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(Input{Text: "Capital of France?"}); err != nil {
		t.Fatal(err)
	}
	takeRun(t, c, func(ev Event) {
		if _, ok := ev.(Text); !ok {
			return
		}
		if _, err := other.Open(c.ID(), ""); !errors.Is(err, ErrBusy) {
			t.Errorf("Open from another harness: err = %v, want ErrBusy", err)
		}
		if _, err := other.Read(c.ID(), Window{}); err != nil {
			t.Errorf("Read from another harness: %v", err)
		}
	})
	closeConv(t, c)

	oc, err := other.Open(c.ID(), "")
	if err != nil {
		t.Fatalf("Open from another harness after Close: %v", err)
	}
	closeConv(t, oc)
}
