package durable

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/avienor/durable-agent/model"
	"github.com/avienor/durable-agent/tool"
)

func TestCutKeepsTheNewestTurnsUnderTheBudget(t *testing.T) {
	tests := []struct {
		name   string
		tokens []int
		want   int
	}{
		{name: "no turn", tokens: nil, want: 0},
		{name: "one short turn is summarized", tokens: []int{300}, want: 1},
		{name: "short history keeps only the newest turn", tokens: []int{300, 400, 500}, want: 2},
		{name: "long history keeps what fits", tokens: []int{10_000, 10_000, 8_000, 5_000}, want: 2},
		{name: "a newest turn over the budget is summarized too", tokens: []int{5_000, 30_000}, want: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cut(tt.tokens, 20_000); got != tt.want {
				t.Errorf("cut(%v) = %d, want %d", tt.tokens, got, tt.want)
			}
		})
	}
}

func TestSummaryRequestShortensToolResults(t *testing.T) {
	long := strings.Repeat("x", 5000)
	history := []model.HistoryMessage{
		model.UserText("Read a.txt."),
		model.Message{Role: model.RoleAssistant, Model: "gpt-a", StopReason: model.Stop, Content: []model.Part{
			model.ToolCall{ID: "c1", Name: "read", Arguments: `{"path":"a.txt"}`},
		}},
		model.ToolResultMessage{CallID: "c1", Name: "read", Text: long},
	}
	req := summaryRequest(choice{model: "gpt-a"}, "", history, "keep the file names", 0)

	if req.Model != "gpt-a" || len(req.Tools) != 0 || len(req.Messages) != 1 {
		t.Fatalf("request = %+v, want one message to gpt-a and no tools", req)
	}
	text := req.Messages[0].(model.Message).Text()
	if strings.Contains(text, long) || !strings.Contains(text, strings.Repeat("x", 2000)) {
		t.Errorf("the tool result is not cut to its first 2000 characters")
	}
	for _, want := range []string{"Read a.txt.", `read({"path":"a.txt"})`, "keep the file names"} {
		if !strings.Contains(text, want) {
			t.Errorf("request text lacks %q", want)
		}
	}
}

func TestCompactReplacesOlderTurnsWithASummary(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Paris.")}},
		{deltas: []model.TextDelta{text(0, "Rome.")}},
		{deltas: []model.TextDelta{text(0, "The user asked for capitals.")}},
		{deltas: []model.TextDelta{text(0, "Berlin.")}},
	}}
	h := open(t, m)
	id, _ := ask(t, h, ID{}, "gpt-a", "Capital of France?")
	ask(t, h, id, "", "Capital of Italy?")

	c, err := h.Open(t.Context(), id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(Input{Compact: true, Text: "keep the countries"}); err != nil {
		t.Fatal(err)
	}
	evs := takeRun(t, c, nil)
	closeConv(t, c)
	if !slices.Contains(evs, Event(Compacted{Summary: "The user asked for capitals."})) || end(evs) != (RunAnswered{}) {
		t.Errorf("events = %+v, want Compacted with the summary, then RunAnswered", evs)
	}
	conv, err := h.Read(id, Window{})
	if err != nil {
		t.Fatal(err)
	}
	compacted := conv.Runs[2]
	if len(compacted.Turns) != 0 || len(compacted.Compactions) != 1 {
		t.Fatalf("the run that compacted = %+v, want one compaction and no turn", compacted)
	}
	cp := compacted.Compactions[0]
	if summary, ok := cp.Summary(); !ok || summary != "The user asked for capitals." || cp.Focus != "keep the countries" || cp.Before != 0 {
		t.Errorf("compaction = %+v with summary %q, %v; want the summary, the focus, before turn 0", cp, summary, ok)
	}

	summarized := m.requests[2].Messages[0].(model.Message).Text()
	if !strings.Contains(summarized, "Capital of France?") || strings.Contains(summarized, "Capital of Italy?") ||
		!strings.Contains(summarized, "keep the countries") {
		t.Errorf("summary request = %q, want the first turn and the focus, not the newest turn", summarized)
	}

	ask(t, h, id, "", "Capital of Germany?")
	sent := withoutSent(m.requests[3].Messages)
	if first := sent[0].(model.Message).Text(); !strings.Contains(first, "<summary>\nThe user asked for capitals.\n</summary>") {
		t.Errorf("history starts with %q, want the summary", first)
	}
	want := []model.HistoryMessage{
		model.UserText("Capital of Italy?"),
		assistant("gpt-a", model.Stop, model.Text{Text: "Rome."}),
		model.UserText("Capital of Germany?"),
	}
	if !reflect.DeepEqual(sent[1:], want) {
		t.Errorf("history after the summary = %+v, want %+v", sent[1:], want)
	}
}

func twoTurns(t *testing.T, m *fakeModel) (*Harness, ID) {
	t.Helper()
	m.replies = append([]fakeReply{
		{deltas: []model.TextDelta{text(0, "Paris.")}},
		{deltas: []model.TextDelta{text(0, "Rome.")}},
	}, m.replies...)
	h := open(t, m)
	id, _ := ask(t, h, ID{}, "gpt-a", "Capital of France?")
	ask(t, h, id, "", "Capital of Italy?")
	return h, id
}

func TestCompactQueuedDuringACallRunsBeforeTheNextTurn(t *testing.T) {
	release := make(chan struct{})
	call := callTo("c1", "gate", "{}")
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{call}},
		{deltas: []model.TextDelta{text(0, "Ran the tests.")}},
		{deltas: []model.TextDelta{text(0, "All tests pass.")}},
	}}
	h := openWith(t, m, Config{Tools: []tool.Tool{gate(release)}})
	c := openConv(t, h, "Run the tests.")

	evs := takeRun(t, c, func(ev Event) {
		switch ev.(type) {
		case CallStarted:
			if _, err := c.Send(Input{Compact: true}); err != nil {
				t.Fatal(err)
			}
		case InputQueued:
			close(release)
		}
	})
	checkEvents(t, evs, []Event{
		InputJoined{InputID{1}},
		AttemptStarted{Turn: 1, Attempt: 1},
		CallStarted{Call: call, Execution: 1},
		InputQueued{Input: InputID{2}, Compact: true},
		CallEnded{Result: tool.Result(call, tool.Output{}, nil)},
		InputJoined{InputID{2}},
		Compacting{Attempt: 1, Reason: CompactManual},
		Compacted{Summary: "Ran the tests."},
		AttemptStarted{Turn: 2, Attempt: 1},
		Text{Delta: text(0, "All tests pass.")},
		RunAnswered{},
	})
	if summarized := m.requests[1].Messages[0].(model.Message).Text(); !strings.Contains(summarized, "Run the tests.") {
		t.Errorf("summary request = %q, want the turn with the call", summarized)
	}
	if sent := m.requests[2].Messages; len(sent) != 1 || !strings.Contains(sent[0].(model.Message).Text(), "<summary>\nRan the tests.\n</summary>") {
		t.Errorf("history after the summary = %+v, want the summary alone", sent)
	}
	conv, err := h.Read(c.ID(), Window{})
	if err != nil {
		t.Fatal(err)
	}
	if r := conv.Runs[0]; len(r.Turns) != 2 || len(r.Compactions) != 1 || r.Compactions[0].Before != 1 {
		t.Errorf("Read = %+v, want two turns with the compaction between them", r)
	}
}

func TestCompactCutOffByACrashAsksForTheSameSummary(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "The user")}, crash: true},
		{deltas: []model.TextDelta{text(0, "The user asked for capitals.")}},
	}}
	h, id := twoTurns(t, m)
	useClock(h)
	r, _, err := h.accept(id, Input{Compact: true}, choice{model: "gpt-a"})
	if err != nil {
		t.Fatal(err)
	}
	crash(t, func() { h.drive(t.Context(), id, r, quiet()) })

	evs := resume(t, h, id)
	want := []Event{Compacting{Attempt: 2, Reason: CompactManual}, Compacted{Summary: "The user asked for capitals."}, RunAnswered{}}
	if !reflect.DeepEqual(evs, want) {
		t.Errorf("resumed with %+v, want %+v", evs, want)
	}
	if !reflect.DeepEqual(m.requests[2], m.requests[3]) {
		t.Errorf("the retry asked %+v, want the request the crash cut off, %+v", m.requests[3], m.requests[2])
	}
}

func TestAbortedCompactLeavesTheHistory(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "The user")}, hang: true},
		{deltas: []model.TextDelta{text(0, "Berlin.")}},
	}}
	h, id := twoTurns(t, m)
	c, err := h.Open(t.Context(), id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(Input{Compact: true}); err != nil {
		t.Fatal(err)
	}
	evs := takeRun(t, c, func(ev Event) {
		if _, ok := ev.(Compacting); ok {
			if err := c.Abort(); err != nil {
				t.Fatal(err)
			}
		}
	})
	closeConv(t, c)
	if end(evs) != (RunAborted{}) {
		t.Fatalf("events = %+v, want the run aborted", evs)
	}

	ask(t, h, id, "", "Capital of Germany?")
	checkHistory(t, m, 3, []model.HistoryMessage{
		model.UserText("Capital of France?"),
		assistant("gpt-a", model.Stop, model.Text{Text: "Paris."}),
		model.UserText("Capital of Italy?"),
		assistant("gpt-a", model.Stop, model.Text{Text: "Rome."}),
		model.UserText("Capital of Germany?"),
	})
}

func window(n int) func(context.Context, string) (int, error) {
	return func(context.Context, string) (int, error) { return n, nil }
}

// A 100000-token window leaves 83616 tokens before a compaction.
func TestAnAnswerNearTheWindowIsCompacted(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Paris.")}, usage: model.Usage{Input: 83_000, Output: 1_000}},
		{deltas: []model.TextDelta{text(0, "The user asked for the capital of France.")}},
		{deltas: []model.TextDelta{text(0, "Rome.")}},
	}}
	h := openWith(t, m, Config{ContextWindow: window(100_000)})
	c := openConv(t, h, "Capital of France?")

	checkEvents(t, takeRun(t, c, nil), []Event{
		InputJoined{InputID{1}},
		AttemptStarted{Turn: 1, Attempt: 1},
		Text{Delta: text(0, "Paris.")},
		Compacting{Attempt: 1, Reason: CompactThreshold},
		Compacted{Summary: "The user asked for the capital of France."},
		RunAnswered{},
	})
	if summarized := m.requests[1].Messages[0].(model.Message).Text(); !strings.Contains(summarized, "Paris.") {
		t.Errorf("summary request = %q, want the answer in it", summarized)
	}
	send(t, c, "Capital of Italy?")
	takeRun(t, c, nil)
	checkHistory(t, m, 2, []model.HistoryMessage{
		summaryMessage("The user asked for the capital of France."),
		model.UserText("Capital of Italy?"),
	})

	conv, err := h.Read(c.ID(), Window{})
	if err != nil {
		t.Fatal(err)
	}
	r := conv.Runs[0]
	answer, ok := r.Answer()
	if !ok || answer.Text() != "Paris." || len(r.Compactions) != 1 || r.Compactions[0].Reason != CompactThreshold || r.Compactions[0].Before != 1 {
		t.Errorf("Read = %+v, want the answer, then a compaction for the window", r)
	}
}

func TestAToolRoundNearTheWindowIsCompactedOnce(t *testing.T) {
	release := make(chan struct{})
	close(release)
	call := callTo("c1", "gate", "{}")
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{call}, usage: model.Usage{Input: 90_000}},
		{deltas: []model.TextDelta{text(0, "The user ran the tests.")}, usage: model.Usage{Input: 95_000}},
		{deltas: []model.TextDelta{text(0, "All tests pass.")}, usage: model.Usage{Input: 10_000}},
	}}
	h := openWith(t, m, Config{Tools: []tool.Tool{gate(release)}, ContextWindow: window(100_000)})
	c := openConv(t, h, "Run the tests.")

	checkEvents(t, takeRun(t, c, nil), []Event{
		InputJoined{InputID{1}},
		AttemptStarted{Turn: 1, Attempt: 1},
		CallStarted{Call: call, Execution: 1},
		CallEnded{Result: tool.Result(call, tool.Output{}, nil)},
		Compacting{Attempt: 1, Reason: CompactThreshold},
		Compacted{Summary: "The user ran the tests."},
		AttemptStarted{Turn: 2, Attempt: 1},
		Text{Delta: text(0, "All tests pass.")},
		RunAnswered{},
	})
}

// A 16384-token window leaves too little for the oh-my-pi reserve, so the
// summary request still gets most of what is left.
func TestASmallWindowStillSendsTheConversationToSummarize(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{answer("Paris."), answer("Rome."), answer("The user asked for capitals.")}}
	h := openWith(t, m, Config{ContextWindow: window(16_384)})
	id, _ := ask(t, h, ID{}, "gpt-a", "Capital of France?")
	ask(t, h, id, "", "Capital of Italy?")
	compact(t, h, id)

	if got := summaryRequestText(t, m, 2); !strings.Contains(got, "Capital of France?") {
		t.Errorf("summary request = %q, want it to hold the first turn", got)
	}
}

// An answer the model finished before the user stopped the run counts, so
// the run ends answered without the summary its size would ask for.
func TestAbortAfterAFullAnswerSkipsItsSummary(t *testing.T) {
	m := &fakeModel{}
	h := openWith(t, m, Config{ContextWindow: window(100_000)})
	c, err := h.Open(t.Context(), ID{}, "gpt-a", "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	m.replies = []fakeReply{{
		deltas: []model.TextDelta{text(0, "Paris.")},
		usage:  model.Usage{Input: 90_000},
		then: func() {
			if err := c.Abort(); err != nil {
				t.Error(err)
			}
		},
	}}
	send(t, c, "Capital of France?")
	evs := takeRun(t, c, nil)

	if end(evs) != (RunAnswered{}) || len(m.requests) != 1 {
		t.Errorf("ended with %+v after %d requests, want answered after 1", end(evs), len(m.requests))
	}
}

// A run the user stopped before a crash ends as aborted on its own, so a
// slow model list cannot hold it.
func TestAResumedAbortDoesNotLookUpTheWindow(t *testing.T) {
	looked := false
	h := openWith(t, &fakeModel{}, Config{ContextWindow: func(context.Context, string) (int, error) {
		looked = true
		return 100_000, nil
	}})
	id := newID()
	r, _, err := h.accept(id, Input{Text: "Capital of France?"}, choice{model: "gpt-a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.requestAbort(r); err != nil {
		t.Fatal(err)
	}

	if evs := resume(t, h, id); end(evs) != (RunAborted{}) || looked {
		t.Errorf("ended with %+v, looked up the window: %v; want aborted without a lookup", end(evs), looked)
	}
}

func TestACompactionWithNoAttemptHasNoSummary(t *testing.T) {
	if _, ok := (Compaction{}).Summary(); ok {
		t.Error("Summary of an empty compaction reports one")
	}
}
