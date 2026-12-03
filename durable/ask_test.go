package durable

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/avienor/iona/model"
)

func assistant(slug string, reason model.StopReason, parts ...model.Text) model.Message {
	msg := model.Message{Role: model.RoleAssistant, Model: slug, StopReason: reason}
	for _, p := range parts {
		msg.Content = append(msg.Content, p)
	}
	return msg
}

// A follow-up sends the whole conversation, with each answer as it was
// stored: its text and the opaque data OpenAI needs back. Without a model,
// a conversation asks the one its last run asked.
func TestSendContinuesConversation(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa"), text(0, "ris"), text(1, "!")}, opaque: []string{"o0", "o1"}},
		{deltas: []model.TextDelta{text(0, "Berlin")}},
		{deltas: []model.TextDelta{text(0, "Rome")}},
	}}
	h := open(t, m)

	id, evs := ask(t, h, ID{}, "gpt-a", "Capital of France?")
	if id == (ID{}) {
		t.Fatal("a new conversation has the zero ID")
	}
	want := []Event{
		InputJoined{InputID{1}}, // the database's first input
		AttemptStarted{Turn: 1, Attempt: 1},
		Text{Delta: text(0, "Pa")}, Text{Delta: text(0, "ris")}, Text{Delta: text(1, "!")},
		RunAnswered{},
	}
	if !reflect.DeepEqual(withoutPlaces(evs), want) {
		t.Errorf("events = %+v,\nwant %+v", evs, want)
	}
	ask(t, h, id, "gpt-b", "And Germany?")
	ask(t, h, id, "", "And Italy?")

	history := []model.HistoryMessage{
		model.UserText("Capital of France?"),
		assistant("gpt-a", model.Stop, model.Text{Text: "Paris", Opaque: "o0"}, model.Text{Text: "!", Opaque: "o1"}),
		model.UserText("And Germany?"),
	}
	if got := m.requests[1]; got.Model != "gpt-b" || !reflect.DeepEqual(withoutSent(got.Messages), history) {
		t.Errorf("second request = %+v,\nwant model gpt-b and messages %+v", got, history)
	}
	if got := m.requests[2].Model; got != "gpt-b" {
		t.Errorf("third request asked %q, want gpt-b, the model of the run before", got)
	}
}

// Each delta is in the database before the frontend is given it.
func TestSendCommitsBeforeShowing(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "Pa"), text(0, "ris")}}}}
	h := open(t, m)
	c, err := h.Open(ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	if _, err := c.Send(Input{Text: "Capital of France?"}); err != nil {
		t.Fatal(err)
	}

	var shown string
	evs := takeRun(t, c, func(ev Event) {
		d, ok := ev.(Text)
		if !ok {
			return
		}
		shown += d.Delta.Text
		var stored string
		err := h.db.QueryRow(`SELECT COALESCE(group_concat(text, ''), '') FROM (SELECT text FROM deltas ORDER BY seq)`).Scan(&stored)
		// The run goes on as soon as an event is taken, so the database may
		// hold more than was shown by now, never less.
		if err != nil || !strings.HasPrefix(stored, shown) {
			t.Errorf("when %q was shown, the database held %q, %v", shown, stored, err)
		}
	})
	if _, ok := end(evs).(RunAnswered); !ok || shown != "Paris" {
		t.Errorf("shown %q, run ended with %+v; want %q answered", shown, end(evs), "Paris")
	}
}

func TestOpenUnknownConversation(t *testing.T) {
	h := open(t, &fakeModel{})
	id := newID()

	_, err := h.Open(id, "gpt-a")
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), id.String()) {
		t.Errorf("err = %v, want ErrNotFound naming %s", err, id)
	}
	if _, err := h.Open(ID{}, ""); err == nil {
		t.Error("Open of a new conversation without a model succeeded")
	}
}

// An answer that did not finish still ends its run, and the next input
// sends it back as it was cut off.
func TestSendKeepsCutOffAnswer(t *testing.T) {
	refused := errors.New("model request failed with HTTP 400: invalid_request")
	tests := []struct {
		name   string
		reason model.StopReason
		err    error
		end    Event
	}{
		{name: "error", reason: model.StopError, err: refused, end: RunFailed{Failure: refused.Error()}},
		{name: "aborted", reason: model.StopAborted, err: context.Canceled, end: RunAborted{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &fakeModel{replies: []fakeReply{
				{deltas: []model.TextDelta{text(0, "Par")}, reason: tt.reason, err: tt.err},
				{deltas: []model.TextDelta{text(0, "Berlin")}},
			}}
			h := open(t, m)

			id, evs := ask(t, h, ID{}, "gpt-a", "Capital of France?")
			if !reflect.DeepEqual(end(evs), tt.end) {
				t.Fatalf("run ended with %+v, want %+v", end(evs), tt.end)
			}
			ask(t, h, id, "gpt-a", "And Germany?")
			if got, want := m.requests[1].Messages[1], assistant("gpt-a", tt.reason, model.Text{Text: "Par"}); !reflect.DeepEqual(got, want) {
				t.Errorf("history holds %+v, want %+v", got, want)
			}
		})
	}
}

// Abort while the model streams an answer ends the run as aborted, and the
// text that arrived before it stays stored.
func TestAbortMidAnswerKeepsText(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "1, 2")}, hang: true}}}
	h := open(t, m)
	c := openConv(t, h, "Count to a million.")
	for {
		if _, ok := (<-c.Events()).(Text); ok {
			break
		}
	}
	if err := c.Abort(); err != nil {
		t.Fatal(err)
	}
	if ev := end(takeRun(t, c, nil)); ev != (RunAborted{}) {
		t.Fatalf("run ended with %+v, want aborted", ev)
	}
	conv, err := h.Read(c.ID(), Window{})
	if err != nil {
		t.Fatal(err)
	}
	if answer, ok := conv.Runs[0].Answer(); !ok || answer.StopReason != model.StopAborted || answer.Text() != "1, 2" {
		t.Errorf("Answer() = %+v, %v; want aborted, holding %q", answer, ok, "1, 2")
	}
}

// pointerCall returns its tool call as a *model.ToolCall, which satisfies
// model.Part but is not a part the harness stores.
type pointerCall struct{}

func (pointerCall) Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error) {
	call := &model.ToolCall{ID: "call-1", Name: "read", Arguments: `{"path": "a.txt"}`}
	return model.Message{Role: model.RoleAssistant, Model: req.Model, StopReason: model.Stop, Content: []model.Part{call}}, nil
}

// A part the harness cannot store fails the run and names the part, instead
// of ending the run as answered without the call.
func TestModelPartOfUnknownTypeFailsRun(t *testing.T) {
	h := open(t, pointerCall{})
	_, evs := ask(t, h, ID{}, "gpt-a", "Read a.txt.")
	failed, ok := end(evs).(RunFailed)
	if !ok || !strings.Contains(failed.Failure, "*model.ToolCall") {
		t.Errorf("run ended with %+v, want failed naming *model.ToolCall", end(evs))
	}
}

// Closing a conversation during a run leaves the run unfinished, as a crash
// would. Opening the conversation again goes on with it at once: the attempt
// that Close cut off failed as interrupted, and the next one follows its
// backoff.
func TestCloseLeavesRunUnfinished(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa"), text(0, "ris")}},
		{deltas: []model.TextDelta{text(0, "Paris")}},
	}}
	h := open(t, m)
	clock := useClock(h)
	c, err := h.Open(ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(Input{Text: "Capital of France?"}); err != nil {
		t.Fatal(err)
	}
	for ev := range c.Events() {
		if _, ok := ev.(Text); ok {
			break // "Pa" is shown: leave
		}
	}
	closeConv(t, c)

	conv, err := h.Read(c.ID(), Window{})
	if err != nil {
		t.Fatal(err)
	}
	if reason := conv.Runs[0].StopReason; reason != "" {
		t.Fatalf("after Close the run ended as %q, want it unfinished", reason)
	}

	evs := resume(t, h, c.ID())
	want := []Event{AttemptStarted{Turn: 1, Attempt: 2}, Text{Delta: text(0, "Paris")}, RunAnswered{}}
	if !reflect.DeepEqual(withoutPlaces(evs), want) || len(clock.slept) != 1 {
		t.Errorf("resumed with %+v after waiting %v,\nwant %+v after one backoff", evs, clock.slept, want)
	}
	conv, _ = h.Read(c.ID(), Window{})
	if cut := conv.Runs[0].Turns[0].Attempts[0]; !strings.HasPrefix(cut.Failure, "interrupted") {
		t.Errorf("cut-off attempt = %+v, want it failed as interrupted", cut)
	}
}

// Close waits for a Send in flight, so its input is committed while the
// conversation's lock is still held, and a Send after Close fails.
func TestCloseWaitsForSend(t *testing.T) {
	h := open(t, &fakeModel{})
	c, err := h.Open(ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	// Send's commit reads the clock first: hold it there.
	committing, release := make(chan struct{}), make(chan struct{})
	now := h.now
	h.now = func() time.Time {
		select {
		case <-committing:
		default:
			close(committing)
			<-release
		}
		return now()
	}
	sent := make(chan error)
	go func() {
		_, err := c.Send(Input{Text: "Capital of France?"})
		sent <- err
	}()
	<-committing

	closed := make(chan error)
	go func() { closed <- c.Close() }()
	select {
	case <-closed:
		t.Fatal("Close returned while a Send was committing")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-sent; err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.Send(Input{Text: "Again?"}); !errors.Is(err, errClosed) {
		t.Errorf("Send after Close = %v, want %v", err, errClosed)
	}
}

// A frontend that crashed before it marked a message as handled sends it
// again with the same key after the conversation is opened again, and the
// conversation holds it once.
func TestSendWithKeyStoresOnce(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "Paris")}}}}
	h := open(t, m)
	in := Input{Text: "Capital of France?", Key: "tg:1:7"}

	c, err := h.Open(ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	first, err := c.Send(in)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	takeRun(t, c, nil)
	closeConv(t, c)

	c, err = h.Open(c.ID(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	again, err := c.Send(in)
	if err != nil || again != first {
		t.Fatalf("second Send = %v, %v; want %v, the first input", again, err, first)
	}
	conv, err := h.Read(c.ID(), Window{})
	if err != nil {
		t.Fatal(err)
	}
	if len(conv.Runs) != 1 {
		t.Errorf("the conversation has %d runs, want 1: %+v", len(conv.Runs), conv.Runs)
	}
}

// A frontend finds each input it sent by the key it gave, and each run by
// its place in the conversation.
func TestReadGivesKeysAndOrdinals(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Paris")}},
		{deltas: []model.TextDelta{text(0, "Berlin")}},
	}}
	h := open(t, m)
	c, err := h.Open(ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	sent := []Input{{Text: "Capital of France?", Key: "k1"}, {Text: "And Germany?"}}
	for _, in := range sent {
		if _, err := c.Send(in); err != nil {
			t.Fatal(err)
		}
		takeRun(t, c, nil)
	}

	conv, err := h.Read(c.ID(), Window{})
	if err != nil {
		t.Fatal(err)
	}
	var ordinals []int
	var got []Input
	for _, r := range conv.Runs {
		ordinals = append(ordinals, r.Ordinal)
		for _, in := range r.Turns[0].Inputs {
			got = append(got, Input{Text: in.Text, Key: in.Key})
		}
	}
	if !reflect.DeepEqual(ordinals, []int{1, 2}) {
		t.Errorf("ordinals = %v, want [1 2]", ordinals)
	}
	if !reflect.DeepEqual(got, sent) {
		t.Errorf("inputs = %+v, want %+v", got, sent)
	}
}

// A frontend reads the newest runs of a conversation that never resets, and
// reads again from the run that may still change.
func TestReadWindow(t *testing.T) {
	m := &fakeModel{}
	for _, s := range []string{"One", "Two", "Three"} {
		m.replies = append(m.replies, fakeReply{deltas: []model.TextDelta{text(0, s)}})
	}
	h := open(t, m)
	id, _ := ask(t, h, ID{}, "gpt-a", "1?")
	ask(t, h, id, "", "2?")
	ask(t, h, id, "", "3?")

	for _, tc := range []struct {
		w    Window
		want []int
	}{
		{Window{}, []int{1, 2, 3}},
		{Window{Last: 2}, []int{2, 3}},
		{Window{From: 2}, []int{2, 3}},
		{Window{From: 3, Last: 5}, []int{3}},
	} {
		conv, err := h.Read(id, tc.w)
		if err != nil {
			t.Fatal(err)
		}
		var got []int
		for _, r := range conv.Runs {
			got = append(got, r.Ordinal)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Read(%+v) gave runs %v, want %v", tc.w, got, tc.want)
		}
	}
}

// iona show reads a conversation while another process holds the
// database's write lock in the middle of a run.
func TestReadWhileAnotherProcessWrites(t *testing.T) {
	dir := t.TempDir()
	h, err := Open(dir, &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "Hi")}}}}, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	id, _ := ask(t, h, ID{}, "gpt-a", "Hello?")
	other, err := Open(dir, &fakeModel{}, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := other.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	if _, err := h.Read(id, Window{}); err != nil {
		t.Fatalf("Read while another process writes: %v", err)
	}
}

// A frontend that read a conversation while a run goes on drops each Text
// the read already holds: one whose Seq is at most its attempt's Seq.
func TestTextGivesItsPlaceInRead(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Hi")}},
		{deltas: []model.TextDelta{text(0, "Pa"), text(0, "ris")}},
	}}
	h := open(t, m)
	id, _ := ask(t, h, ID{}, "gpt-a", "Hello")
	c, err := h.Open(id, "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	if _, err := c.Send(Input{Text: "Capital of France?"}); err != nil {
		t.Fatal(err)
	}

	var texts []Text
	var read Attempt
	takeRun(t, c, func(ev Event) {
		tx, ok := ev.(Text)
		if !ok {
			return
		}
		texts = append(texts, tx)
		if len(texts) == 1 {
			conv, err := h.Read(id, Window{From: tx.Run})
			if err != nil {
				t.Error(err)
				return
			}
			read = conv.Runs[0].Turns[tx.Turn-1].Attempts[tx.Attempt-1]
		}
	})

	want := []Text{
		{Delta: text(0, "Pa"), Run: 2, Turn: 1, Attempt: 1, Seq: 1},
		{Delta: text(0, "ris"), Run: 2, Turn: 1, Attempt: 1, Seq: 2},
	}
	if !reflect.DeepEqual(texts, want) {
		t.Fatalf("texts = %+v,\nwant %+v", texts, want)
	}
	// The second delta may commit before the read: emit returns once the
	// first is taken.
	var held strings.Builder
	for _, tx := range texts[:read.Seq] {
		held.WriteString(tx.Delta.Text)
	}
	if read.Seq < 1 || read.Answer.Text() != held.String() {
		t.Errorf("the read holds %q up to Seq %d, want the text of every Text up to it, %q", read.Answer.Text(), read.Seq, held.String())
	}
}

// The model is told when the user sent each input: the time the frontend
// gives, or else the time the input was stored.
func TestInputCarriesWhenItWasSent(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Morning.")}},
		{deltas: []model.TextDelta{text(0, "Hi.")}},
	}}
	h := open(t, m)
	clk := useClock(h)
	written := clk.t.Add(-3 * time.Hour) // sent while Iona was not running

	c, err := h.Open(ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	for _, in := range []Input{{Text: "Good morning.", Sent: written}, {Text: "Hello."}} {
		if _, err := c.Send(in); err != nil {
			t.Fatal(err)
		}
		takeRun(t, c, nil)
	}

	var got []time.Time
	for _, msg := range m.requests[1].Messages {
		if msg, ok := msg.(model.Message); ok && msg.Role == model.RoleUser {
			got = append(got, msg.Sent)
		}
	}
	if len(got) != 2 || !got[0].Equal(written) || !got[1].Equal(clk.t) {
		t.Errorf("sent times = %v, want %v and %v", got, written, clk.t)
	}
	if now := m.requests[1].Now; !now.Equal(clk.t) {
		t.Errorf("the request was built at %v, want %v", now, clk.t)
	}
}
