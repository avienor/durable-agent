package durable

import (
	"context"
	"errors"
	"io"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avienor/durable-agent/model"
	"github.com/avienor/durable-agent/tool"
)

func gate(release <-chan struct{}) tool.Tool {
	return fakeTool("gate", tool.Unsafe, func(ctx context.Context, _ string, _ io.Writer) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

func openConv(t *testing.T, h *Harness, text string) *Conv {
	t.Helper()
	c, err := h.Open(t.Context(), ID{}, "gpt-a", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeConv(t, c) })
	send(t, c, text)
	return c
}

func send(t *testing.T, c *Conv, text string) {
	t.Helper()
	if _, err := c.Send(Input{Text: text}); err != nil {
		t.Fatalf("Send(%q): %v", text, err)
	}
}

func checkEvents(t *testing.T, got, want []Event) {
	t.Helper()
	if !reflect.DeepEqual(withoutPlaces(got), want) {
		t.Errorf("events:\n got %+v\nwant %+v", got, want)
	}
}

func checkHistory(t *testing.T, m *fakeModel, i int, want []model.HistoryMessage) {
	t.Helper()
	if len(m.requests) <= i || !reflect.DeepEqual(withoutSent(m.requests[i].Messages), want) {
		t.Errorf("request %d's history:\n got %+v\nwant %+v", i, m.requests[min(i, len(m.requests)-1)].Messages, want)
	}
}

func TestSteerDuringCall(t *testing.T) {
	release := make(chan struct{})
	call := callTo("c1", "gate", "{}")
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{call}},
		{deltas: []model.TextDelta{text(0, "Using pnpm.")}},
	}}
	h := openWith(t, m, Config{Tools: []tool.Tool{gate(release)}})
	c := openConv(t, h, "Run the tests.")

	evs := takeRun(t, c, func(ev Event) {
		switch ev.(type) {
		case CallStarted:
			send(t, c, "Use pnpm.")
		case InputQueued:
			conv, err := h.Read(c.ID(), Window{})
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"Use pnpm."}; !reflect.DeepEqual(texts(conv.Runs[0].Waiting), want) {
				t.Errorf("Read while the steer waits: Waiting = %+v, want %+v", conv.Runs[0].Waiting, want)
			}
			close(release)
		}
	})
	result := tool.Result(call, tool.Output{}, nil)
	checkEvents(t, evs, []Event{
		InputJoined{InputID{1}},
		AttemptStarted{Turn: 1, Attempt: 1},
		CallStarted{Call: call, Execution: 1},
		InputQueued{Input: InputID{2}, Text: "Use pnpm."},
		CallEnded{Result: result},
		InputJoined{InputID{2}},
		AttemptStarted{Turn: 2, Attempt: 1},
		Text{Delta: text(0, "Using pnpm.")},
		RunAnswered{},
	})
	checkHistory(t, m, 1, []model.HistoryMessage{
		model.UserText("Run the tests."),
		model.Message{Role: model.RoleAssistant, Model: "gpt-a", StopReason: model.Stop, Content: []model.Part{call}},
		result,
		model.UserText("Use pnpm."),
	})

	conv, err := h.Read(c.ID(), Window{})
	if err != nil {
		t.Fatal(err)
	}
	if len(conv.Runs) != 1 || len(conv.Runs[0].Turns) != 2 || len(conv.Runs[0].Waiting) != 0 ||
		!reflect.DeepEqual(texts(conv.Runs[0].Turns[1].Inputs), []string{"Use pnpm."}) {
		t.Errorf("Read = %+v; want one run whose second turn has the steer, and nothing waiting", conv.Runs)
	}
}

func TestTwoSteersJoinInOrder(t *testing.T) {
	release := make(chan struct{})
	call := callTo("c1", "gate", "{}")
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{call}},
		{deltas: []model.TextDelta{text(0, "ok")}},
	}}
	h := openWith(t, m, Config{Tools: []tool.Tool{gate(release)}})
	c := openConv(t, h, "Go.")

	queued := 0
	evs := takeRun(t, c, func(ev Event) {
		switch ev.(type) {
		case CallStarted:
			send(t, c, "First.")
			send(t, c, "Second.")
		case InputQueued:
			if queued++; queued == 2 {
				close(release)
			}
		}
	})
	checkEvents(t, evs, []Event{
		InputJoined{InputID{1}},
		AttemptStarted{Turn: 1, Attempt: 1},
		CallStarted{Call: call, Execution: 1},
		InputQueued{Input: InputID{2}, Text: "First."},
		InputQueued{Input: InputID{3}, Text: "Second."},
		CallEnded{Result: tool.Result(call, tool.Output{}, nil)},
		InputJoined{InputID{2}},
		InputJoined{InputID{3}},
		AttemptStarted{Turn: 2, Attempt: 1},
		Text{Delta: text(0, "ok")},
		RunAnswered{},
	})
	history := withoutSent(m.requests[1].Messages)
	if got := history[len(history)-2:]; !reflect.DeepEqual(got, []model.HistoryMessage{model.UserText("First."), model.UserText("Second.")}) {
		t.Errorf("the second request ends with %+v; want both steers in order", got)
	}
}

func TestSteerWhileAnswering(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa"), text(0, "ris")}},
		{deltas: []model.TextDelta{text(0, "Madrid")}},
	}}
	h := open(t, m)
	c := openConv(t, h, "Capital of France?")

	first := takeRun(t, c, func(ev Event) {
		if tx, ok := ev.(Text); ok && tx.Delta == text(0, "Pa") {
			send(t, c, "And Spain?")
		}
	})
	second := takeRun(t, c, nil)
	checkEvents(t, append(first, second...), []Event{
		InputJoined{InputID{1}},
		AttemptStarted{Turn: 1, Attempt: 1},
		Text{Delta: text(0, "Pa")},
		Text{Delta: text(0, "ris")},
		InputQueued{Input: InputID{2}, Text: "And Spain?"},
		RunAnswered{},
		InputJoined{InputID{2}},
		AttemptStarted{Turn: 1, Attempt: 1},
		Text{Delta: text(0, "Madrid")},
		RunAnswered{},
	})
	checkHistory(t, m, 1, []model.HistoryMessage{
		model.UserText("Capital of France?"),
		model.Message{Role: model.RoleAssistant, Model: "gpt-a", StopReason: model.Stop, Content: []model.Part{model.Text{Text: "Paris"}}},
		model.UserText("And Spain?"),
	})
}

func TestSteerStartsRunWithOpenedModel(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "P")}, crash: true},
		{deltas: []model.TextDelta{text(0, "Pa"), text(0, "ris")}},
		{deltas: []model.TextDelta{text(0, "Madrid")}},
	}}
	h := open(t, m)
	useClock(h)
	id := crashRun(t, h, "Capital of France?")

	c, err := h.Open(t.Context(), id, "gpt-b", "high")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	takeRun(t, c, func(ev Event) {
		if tx, ok := ev.(Text); ok && tx.Delta == text(0, "Pa") {
			send(t, c, "And Spain?")
		}
	})
	takeRun(t, c, nil)
	var got []string
	for _, req := range m.requests {
		got = append(got, req.Model+"@"+string(req.Effort))
	}
	if want := []string{"gpt-a@", "gpt-a@", "gpt-b@high"}; !reflect.DeepEqual(got, want) {
		t.Errorf("models asked = %v, want %v", got, want)
	}
	conv, err := h.Read(id, Window{})
	if err != nil {
		t.Fatal(err)
	}
	if r := conv.Runs[1]; r.Model != "gpt-b" || r.Effort != "high" {
		t.Errorf("the queued input's run stored %s at %q, want gpt-b at high", r.Model, r.Effort)
	}
}

func TestAbortDropsWaitingInputs(t *testing.T) {
	call := callTo("c1", "gate", "{}")
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{call}},
		{deltas: []model.TextDelta{text(0, "ok")}},
	}}
	h := openWith(t, m, Config{Tools: []tool.Tool{gate(nil)}})
	c := openConv(t, h, "Go.")

	evs := takeRun(t, c, func(ev Event) {
		switch ev.(type) {
		case CallStarted:
			send(t, c, "Use pnpm.")
		case InputQueued:
			if err := c.Abort(); err != nil {
				t.Errorf("Abort: %v", err)
			}
		}
	})
	checkEvents(t, evs[len(evs)-3:], []Event{
		CallEnded{Result: tool.Result(call, tool.Output{}, errCallAborted)},
		InputDropped{InputID{2}},
		RunAborted{},
	})

	send(t, c, "Again.")
	takeRun(t, c, nil)
	history := withoutSent(m.requests[1].Messages)
	if last := history[len(history)-1]; !reflect.DeepEqual(last, model.UserText("Again.")) || len(history) != 4 {
		t.Errorf("the next run's history = %+v; want the aborted run, then only the new input", history)
	}
	conv, err := h.Read(c.ID(), Window{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Use pnpm."}; !reflect.DeepEqual(texts(conv.Runs[0].Dropped), want) {
		t.Errorf("the aborted run's dropped inputs = %+v, want %+v", conv.Runs[0].Dropped, want)
	}
}

func TestFailureDropsWaitingInputs(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Pa"), text(0, "r")}, reason: model.StopError, err: errors.New("bad request")},
	}}
	h := open(t, m)
	c := openConv(t, h, "Capital of France?")

	evs := takeRun(t, c, func(ev Event) {
		if tx, ok := ev.(Text); ok && tx.Delta == text(0, "Pa") {
			send(t, c, "And Spain?")
		}
	})
	checkEvents(t, evs[len(evs)-3:], []Event{
		InputQueued{Input: InputID{2}, Text: "And Spain?"},
		InputDropped{InputID{2}},
		RunFailed{Failure: "bad request", Kind: FailureOther},
	})
	conv, err := h.Read(c.ID(), Window{})
	if err != nil {
		t.Fatal(err)
	}
	if len(conv.Runs) != 1 || len(conv.Runs[0].Dropped) != 1 {
		t.Errorf("Read = %+v; want one run with the steer dropped", conv.Runs)
	}
}

func TestSendWhileRunWaitsForFrontend(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Paris")}},
		{deltas: []model.TextDelta{text(0, "Madrid, Rome")}},
	}}
	h := open(t, m)
	c := openConv(t, h, "Capital of France?")

	sent := make(chan error)
	go func() {
		for _, s := range []string{"And Spain?", "And Italy?"} {
			if _, err := c.Send(Input{Text: s}); err != nil {
				sent <- err
				return
			}
		}
		sent <- nil
	}()
	select {
	case err := <-sent:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Send waited for the frontend")
	}

	evs := append(takeRun(t, c, nil), takeRun(t, c, nil)...)
	checkEvents(t, evs, []Event{
		InputJoined{InputID{1}},
		InputQueued{Input: InputID{2}, Text: "And Spain?"},
		InputQueued{Input: InputID{3}, Text: "And Italy?"},
		AttemptStarted{Turn: 1, Attempt: 1},
		Text{Delta: text(0, "Paris")},
		RunAnswered{},
		InputJoined{InputID{2}},
		InputJoined{InputID{3}},
		AttemptStarted{Turn: 1, Attempt: 1},
		Text{Delta: text(0, "Madrid, Rome")},
		RunAnswered{},
	})
}

func TestSteerDuringBackoff(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{reason: model.StopError, err: errBroken},
		{deltas: []model.TextDelta{text(0, "Paris")}},
		{deltas: []model.TextDelta{text(0, "Madrid")}},
	}}
	h := open(t, m)
	sleeping := make(chan struct{})
	woken := false
	h.sleep = func(ctx context.Context, _ time.Duration, wake <-chan struct{}) (bool, error) {
		if woken {
			return false, nil
		}
		select {
		case <-wake:
		default:
		}
		close(sleeping)
		woke, err := sleep(ctx, time.Hour, wake)
		woken = woke
		return woke, err
	}
	c := openConv(t, h, "Capital of France?")

	first := takeRun(t, c, func(ev Event) {
		if ev == (AttemptStarted{Turn: 1, Attempt: 1}) {
			<-sleeping
			send(t, c, "And Spain?")
		}
	})
	second := takeRun(t, c, nil)
	checkEvents(t, append(first, second...), []Event{
		InputJoined{InputID{1}},
		AttemptStarted{Turn: 1, Attempt: 1},
		InputQueued{Input: InputID{2}, Text: "And Spain?"},
		AttemptStarted{Turn: 1, Attempt: 2},
		Text{Delta: text(0, "Paris")},
		RunAnswered{},
		InputJoined{InputID{2}},
		AttemptStarted{Turn: 1, Attempt: 1},
		Text{Delta: text(0, "Madrid")},
		RunAnswered{},
	})
}

func TestAbortBetweenReadAndCommitDropsInputs(t *testing.T) {
	call := callTo("c1", "echo", "hi")
	for _, tt := range []struct {
		name    string
		answers bool
	}{{"next turn", false}, {"answer", true}} {
		answers := tt.answers
		t.Run(tt.name, func(t *testing.T) {
			h := openWith(t, &fakeModel{}, Config{Tools: []tool.Tool{echo}})
			id := newID()
			r, _, err := h.accept(id, Input{Text: "Go."}, choice{model: "gpt-a"})
			if err != nil {
				t.Fatal(err)
			}
			if !answers {
				msg := model.Message{Role: model.RoleAssistant, Model: "gpt-a", StopReason: model.Stop, Content: []model.Part{call}}
				if _, _, err := h.endAttempt(r, 1, msg, nil, time.Time{}, choice{model: "gpt-a"}, 0); err != nil {
					t.Fatal(err)
				}
				if err := h.storeResult(r, 1, 0, tool.Result(call, tool.Output{}, nil)); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := h.accept(id, Input{Text: "Use pnpm."}, choice{model: "gpt-a"}); err != nil {
				t.Fatal(err)
			}
			if err := h.requestAbort(r); err != nil {
				t.Fatal(err)
			}
			if answers {
				answer := model.Message{Role: model.RoleAssistant, Model: "gpt-a", StopReason: model.Stop}
				if _, _, err := h.endAttempt(r, 1, answer, nil, time.Time{}, choice{model: "gpt-a"}, 0); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := h.startTurn(r, 2, 0); err != nil {
					t.Fatal(err)
				}
				if end, err := h.drive(t.Context(), id, r, quiet()); end != (RunAborted{}) || err != nil {
					t.Fatalf("drive = %+v, %v; want the run aborted", end, err)
				}
			}

			conv, err := h.Read(id, Window{})
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"Use pnpm."}; len(conv.Runs) != 1 || !reflect.DeepEqual(texts(conv.Runs[0].Dropped), want) {
				t.Errorf("runs = %+v; want one run, with the steer dropped", conv.Runs)
			}
		})
	}
}

// pauseIn holds the first clock read made directly by the named Harness
// method until release is called.
func pauseIn(t *testing.T, h *Harness, method string) (paused, release func()) {
	p, r := make(chan struct{}), make(chan struct{})
	var once sync.Once
	now := h.now
	h.now = func() time.Time {
		pc, _, _, _ := runtime.Caller(1)
		if strings.HasSuffix(runtime.FuncForPC(pc).Name(), ".(*Harness)."+method) {
			once.Do(func() { close(p); <-r })
		}
		return now()
	}
	paused = func() {
		t.Helper()
		select {
		case <-p:
		case <-time.After(5 * time.Second):
			t.Fatalf("the harness never read the clock in %s", method)
		}
	}
	return paused, func() { close(r) }
}

func TestAbortAsAnswerEndsStopsNextRun(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "one"), text(0, "two")}},
		{deltas: []model.TextDelta{text(0, "Never sent.")}},
	}}
	h := open(t, m)
	paused, release := pauseIn(t, h, "abortOpenRun")
	c := openConv(t, h, "First.")
	send(t, c, "Steer.")
	for {
		if _, ok := (<-c.Events()).(Text); ok {
			break
		}
	}
	aborted := make(chan error, 1)
	go func() { aborted <- c.Abort() }()
	paused()
	if ev := end(takeRun(t, c, nil)); ev != (RunAnswered{}) {
		t.Fatalf("first run ended with %+v, want answered", ev)
	}
	release()
	if err := <-aborted; err != nil {
		t.Fatal(err)
	}
	checkEvents(t, takeRun(t, c, nil), []Event{InputJoined{InputID{2}}, RunAborted{}})
	if len(m.requests) != 1 {
		t.Errorf("sent %d requests, want only the first run's", len(m.requests))
	}
}

func TestSteerJustBeforeAnswerCommitsIsQueued(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Paris")}},
		{deltas: []model.TextDelta{text(0, "Madrid")}},
	}}
	h := open(t, m)
	paused, release := pauseIn(t, h, "endAttempt")
	c := openConv(t, h, "Capital of France?")
	evs := []Event{<-c.Events(), <-c.Events(), <-c.Events()}
	paused()
	send(t, c, "And Spain?")
	release()
	evs = append(evs, takeRun(t, c, nil)...)
	checkEvents(t, append(evs, takeRun(t, c, nil)...), []Event{
		InputJoined{InputID{1}},
		AttemptStarted{Turn: 1, Attempt: 1},
		Text{Delta: text(0, "Paris")},
		InputQueued{Input: InputID{2}, Text: "And Spain?"},
		RunAnswered{},
		InputJoined{InputID{2}},
		AttemptStarted{Turn: 1, Attempt: 1},
		Text{Delta: text(0, "Madrid")},
		RunAnswered{},
	})
}

func TestSteerJustBeforeTurnStartsIsQueued(t *testing.T) {
	call := callTo("c1", "echo", "hi")
	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "Done.")}}}}
	h := openWith(t, m, Config{Tools: []tool.Tool{echo}})
	id := newID()
	r, _, err := h.accept(id, Input{Text: "Go."}, choice{model: "gpt-a"})
	if err != nil {
		t.Fatal(err)
	}
	msg := model.Message{Role: model.RoleAssistant, Model: "gpt-a", StopReason: model.Stop, Content: []model.Part{call}}
	if _, _, err := h.endAttempt(r, 1, msg, nil, time.Time{}, choice{model: "gpt-a"}, 0); err != nil {
		t.Fatal(err)
	}
	if err := h.storeResult(r, 1, 0, tool.Result(call, tool.Output{}, nil)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.accept(id, Input{Text: "Use pnpm."}, choice{model: "gpt-a"}); err != nil {
		t.Fatal(err)
	}
	var evs []Event
	f := &frontend{choice: choice{model: "gpt-a"}, emit: func(ev Event) error {
		evs = append(evs, ev)
		if ev == (InputQueued{Input: InputID{2}, Text: "Use pnpm."}) {
			if _, _, err := h.accept(id, Input{Text: "Use yarn."}, choice{model: "gpt-a"}); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}}
	end, err := h.drive(t.Context(), id, r, f)
	if err != nil {
		t.Fatal(err)
	}
	checkEvents(t, append(evs, end), []Event{
		InputQueued{Input: InputID{2}, Text: "Use pnpm."},
		InputQueued{Input: InputID{3}, Text: "Use yarn."},
		InputJoined{InputID{2}},
		InputJoined{InputID{3}},
		AttemptStarted{Turn: 2, Attempt: 1},
		Text{Delta: text(0, "Done.")},
		RunAnswered{},
	})
}
