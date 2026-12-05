package durable

import (
	"strings"
	"testing"

	"github.com/avienor/durable-agent/model"
)

func compact(t *testing.T, h *Harness, id ID) []Event {
	t.Helper()
	c, err := h.Open(t.Context(), id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	if _, err := c.Send(Input{Compact: true}); err != nil {
		t.Fatal(err)
	}
	return takeRun(t, c, nil)
}

func answer(s string) fakeReply { return fakeReply{deltas: []model.TextDelta{text(0, s)}} }

var overflow = fakeReply{reason: model.StopError, err: model.ErrContextOverflow}

// big returns a question of about tokens estimated tokens that starts with
// name.
func big(name string, tokens int) string {
	return name + " " + strings.Repeat("word ", tokens*4/5)
}

func summaryRequestText(t *testing.T, m *fakeModel, i int) string {
	t.Helper()
	return m.requests[i].Messages[0].(model.Message).Text()
}

func TestOverflowCompactsAndAsksAgain(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{overflow, answer("The user asked for capitals."), answer("Berlin.")}}
	h, id := twoTurns(t, m)
	c, err := h.Open(t.Context(), id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, "Capital of Germany?")
	evs := takeRun(t, c, nil)
	closeConv(t, c)

	checkEvents(t, evs, []Event{
		InputJoined{InputID{3}},
		AttemptStarted{Turn: 1, Attempt: 1},
		Compacting{Attempt: 1, Reason: CompactOverflow},
		Compacted{Summary: "The user asked for capitals."},
		AttemptStarted{Turn: 1, Attempt: 2},
		Text{Delta: text(0, "Berlin.")},
		RunAnswered{},
	})
	checkHistory(t, m, 4, []model.HistoryMessage{
		summaryMessage("The user asked for capitals."),
		model.UserText("Capital of Germany?"),
	})
	conv, err := h.Read(id, Window{})
	if err != nil {
		t.Fatal(err)
	}
	if turns := conv.Runs[2].Turns; len(turns) != 1 || len(turns[0].Attempts) != 2 || turns[0].Attempts[1].Answer.Text() != "Berlin." {
		t.Errorf("turns = %+v, want one turn whose second attempt answers", turns)
	}
}

// The turn the model refused is what the retry asks, so the summary leaves
// it out even when it alone passes what a compaction keeps.
func TestOverflowNeverSummarizesTheTurnItRetries(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{overflow, answer("The user asked for capitals."), answer("Done.")}}
	h, id := twoTurns(t, m)
	question := big("third", 25_000)
	ask(t, h, id, "", question)

	if got := summaryRequestText(t, m, 3); strings.Contains(got, "third") {
		t.Error("the summary request holds the question the retry asks")
	}
	if sent := m.requests[4].Messages; len(sent) != 2 || sent[1].(model.Message).Text() != question {
		t.Errorf("the retry sent %d messages, want the summary and the question", len(sent))
	}
}

func TestOverflowWithNothingToSummarizeFailsTheRun(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{overflow}}
	h := open(t, m)
	_, evs := ask(t, h, ID{}, "gpt-a", "Capital of France?")

	if _, ok := end(evs).(RunFailed); !ok || len(m.requests) != 1 {
		t.Errorf("ended with %+v after %d requests, want RunFailed after 1", end(evs), len(m.requests))
	}
}

// The question the model refused and the answer to its retry are one turn,
// so a later compaction does not keep the answer without its question.
func TestOverflowRetryKeepsItsQuestionWithTheAnswer(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		overflow, answer("The user asked for capitals."), answer("Berlin."),
		answer("The user asked for three capitals."), answer("Yes."),
	}}
	h, id := twoTurns(t, m)
	ask(t, h, id, "", "Capital of Germany?")
	compact(t, h, id)
	ask(t, h, id, "", "Next?")

	checkHistory(t, m, 6, []model.HistoryMessage{
		summaryMessage("The user asked for three capitals."),
		model.UserText("Next?"),
	})
}

func TestOverflowIsRecoveredOncePerTurn(t *testing.T) {
	busy := fakeReply{reason: model.StopError, err: model.ErrBusy}
	m := &fakeModel{replies: []fakeReply{
		overflow, answer("The user asked for capitals."), busy, overflow,
		answer("The user asked for capitals again."), answer("Berlin."),
	}}
	h, id := twoTurns(t, m)
	useClock(h)
	_, evs := ask(t, h, id, "", "Capital of Germany?")

	if _, ok := end(evs).(RunFailed); !ok || len(m.requests) != 6 {
		t.Errorf("ended with %+v after %d requests, want RunFailed after 6", end(evs), len(m.requests))
	}
}

func TestOverflowAfterASummaryFailsTheRun(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{overflow, answer("The user asked for capitals."), overflow}}
	h, id := twoTurns(t, m)
	_, evs := ask(t, h, id, "", "Capital of Germany?")

	if _, ok := end(evs).(RunFailed); !ok || len(m.requests) != 5 {
		t.Errorf("ended with %+v after %d requests, want RunFailed after 5", end(evs), len(m.requests))
	}
}

// A 100000-token window plans 63616 tokens of conversation per summary
// request, so two turns of 35000 take two requests.
func TestCompactionTooBigForOneRequestGoesInParts(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		answer("A1."), answer("A2."), answer("A3."),
		answer("Summary one."), answer("Summary two."),
		answer("Done."),
	}}
	h, id := bigHistory(t, m)

	evs := compact(t, h, id)
	checkEvents(t, evs, []Event{
		InputJoined{InputID{4}},
		Compacting{Attempt: 1, Reason: CompactManual},
		Compacted{Summary: "Summary one."},
		Compacting{Attempt: 1, Reason: CompactManual},
		Compacted{Summary: "Summary two."},
		RunAnswered{},
	})
	if first := summaryRequestText(t, m, 3); !strings.Contains(first, "first") || strings.Contains(first, "second") {
		t.Errorf("first summary request does not hold the first turn alone")
	}
	if second := summaryRequestText(t, m, 4); !strings.Contains(second, "Summary one.") || !strings.Contains(second, "second") || strings.Contains(second, "first") {
		t.Errorf("second summary request does not hold the first summary and the second turn alone")
	}

	ask(t, h, id, "", "Next?")
	if sent := m.requests[5].Messages; len(sent) != 4 || !strings.Contains(sent[0].(model.Message).Text(), "Summary two.") {
		t.Errorf("history after the parts = %d messages, want the last summary, the third turn and the question", len(sent))
	}
}

// bigHistory asks two turns of 35000 tokens and a short third one with a
// 100000-token window. A compaction keeps the third.
func bigHistory(t *testing.T, m *fakeModel) (*Harness, ID) {
	t.Helper()
	h := openWith(t, m, Config{ContextWindow: window(100_000)})
	id, _ := ask(t, h, ID{}, "gpt-a", big("first", 35_000))
	ask(t, h, id, "", big("second", 35_000))
	ask(t, h, id, "", "third")
	return h, id
}

// A summary carried into the next part leaves room in its request for the
// turn the part covers, even when the summary alone fills the budget.
func TestCarriedSummaryLeavesRoomForTheNextTurn(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		answer("A1."), answer("A2."), answer("A3."),
		answer(big("carried", 64_000)), answer("Summary two."),
	}}
	h, id := bigHistory(t, m)
	compact(t, h, id)

	if second := summaryRequestText(t, m, 4); !strings.Contains(second, "carried") || !strings.Contains(second, "second") {
		t.Error("second summary request does not hold both the carried summary and the second turn")
	}
}

// Send opens an idle compaction without the window. A crash before its
// first request leaves the budget to the retry.
func TestCompactionRecoveredBeforeItsFirstRequestGoesInParts(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		answer("A1."), answer("A2."), answer("A3."),
		answer("Summary one."), answer("Summary two."),
	}}
	h, id := bigHistory(t, m)
	useClock(h)
	if _, _, err := h.accept(id, Input{Compact: true}, choice{model: "gpt-a"}); err != nil {
		t.Fatal(err)
	}
	resume(t, h, id)

	if first := summaryRequestText(t, m, 3); strings.Contains(first, "second") {
		t.Errorf("the summary request after the crash holds both turns")
	}
}

// A 100000-token window plans 63616 tokens, enough for two turns of 14000.
// The model refuses them, so the compaction plans half of what it sent.
func TestSummaryThatOverflowsIsAskedForInHalves(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		answer("A1."), answer("A2."), answer("A3."),
		overflow, answer("Summary one."), answer("Summary two."),
	}}
	h := openWith(t, m, Config{ContextWindow: window(100_000)})
	id, _ := ask(t, h, ID{}, "gpt-a", big("first", 14_000))
	ask(t, h, id, "", big("second", 14_000))
	ask(t, h, id, "", big("third", 14_000))

	evs := compact(t, h, id)
	checkEvents(t, evs, []Event{
		InputJoined{InputID{4}},
		Compacting{Attempt: 1, Reason: CompactManual},
		Compacting{Attempt: 1, Reason: CompactManual},
		Compacted{Summary: "Summary one."},
		Compacting{Attempt: 1, Reason: CompactManual},
		Compacted{Summary: "Summary two."},
		RunAnswered{},
	})
	if refused := summaryRequestText(t, m, 3); !strings.Contains(refused, "first") || !strings.Contains(refused, "second") {
		t.Errorf("the refused summary request does not hold both turns")
	}
	if half := summaryRequestText(t, m, 4); !strings.Contains(half, "first") || strings.Contains(half, "second") {
		t.Errorf("the summary request after the refusal does not hold the first turn alone")
	}
}

func TestSummaryThatOverflowsWhenSmallFailsTheRun(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{overflow}}
	h, id := twoTurns(t, m)
	h.cfg.ContextWindow = window(100_000)

	if _, ok := end(compact(t, h, id)).(RunFailed); !ok || len(m.requests) != 3 {
		t.Errorf("sent %d requests, want the run to fail after the one summary request", len(m.requests))
	}
}
