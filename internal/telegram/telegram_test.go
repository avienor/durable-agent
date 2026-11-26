package telegram

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/avienor/iona/internal/durable"
	"github.com/avienor/iona/internal/model"
)

// The owner's message reaches the model, with the time Telegram says it was
// sent, and its answer reaches the owner's chat. A stranger's message is
// confirmed, so Telegram stops sending it, and gets no answer.
func TestOwnerGetsAnswer(t *testing.T) {
	bot := newFakeBot(t)
	m := &fakeModel{answers: []string{"Paris."}}
	start(t, bot, newInstall(t, m))

	bot.say(stranger, "Who are you?")
	bot.say(owner, "Capital of France?")
	bot.waitFor(t, "an answer", func() bool { return len(bot.sent) > 0 })
	bot.waitConfirmed(t)

	if got, want := bot.sentMessages(), []sentMessage{{Chat: owner, Text: "Paris."}}; !reflect.DeepEqual(got, want) {
		t.Errorf("sent %+v, want %+v", got, want)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.requests) != 1 || !reflect.DeepEqual(m.requests[0].Messages, []model.HistoryMessage{said("Capital of France?")}) {
		t.Errorf("model requests %+v, want one asking %q", m.requests, "Capital of France?")
	}
}

// said returns text as the model is sent a message the fake bot queued.
func said(text string) model.Message {
	msg := model.UserText(text)
	msg.Sent = time.Unix(saidAt, 0)
	return msg
}

// A message Telegram sends again after a restart, because the update was
// not confirmed, is stored once and not answered again.
func TestReplayedMessageStoredOnce(t *testing.T) {
	bot := newFakeBot(t)
	m := &fakeModel{answers: []string{"Paris."}}
	in := newInstall(t, m)
	stop := start(t, bot, in)
	id := bot.say(owner, "Capital of France?")
	bot.waitFor(t, "an answer", func() bool { return len(bot.sent) == 1 })
	stop()

	bot.replay(id)
	start(t, bot, in)
	bot.waitConfirmed(t)

	if got := bot.sentMessages(); len(got) != 1 {
		t.Errorf("sent %+v, want only the first answer", got)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.requests) != 1 {
		t.Errorf("the model was asked %d times, want once", len(m.requests))
	}
}

// An answer whose send ended without telling whether Telegram took it is
// sent again after a restart, marked as a possible repeat.
func TestUnconfirmedSendIsResentMarked(t *testing.T) {
	bot := newFakeBot(t)
	in := newInstall(t, &fakeModel{answers: []string{"Paris."}})
	bot.failSends("drop")
	stop := start(t, bot, in)
	bot.say(owner, "Capital of France?")
	bot.waitFor(t, "the dropped send", func() bool { return len(bot.sent) == 1 })
	stop()

	start(t, bot, in)
	bot.waitFor(t, "the answer sent again", func() bool { return len(bot.sent) == 2 })
	want := []sentMessage{{Chat: owner, Text: "Paris."}, {Chat: owner, Text: "[resent] Paris."}}
	if got := bot.sentMessages(); !reflect.DeepEqual(got, want) {
		t.Errorf("sent %+v, want %+v", got, want)
	}
}

// An answer Telegram refused is sent again unmarked: a refusal means it
// did not reach the owner.
func TestRefusedSendIsResentUnmarked(t *testing.T) {
	bot := newFakeBot(t)
	bot.failSends("refuse")
	start(t, bot, newInstall(t, &fakeModel{answers: []string{"Paris."}}))
	bot.say(owner, "Capital of France?")
	bot.waitFor(t, "the answer", func() bool { return len(bot.sent) == 1 })

	if got, want := bot.sentMessages(), []sentMessage{{Chat: owner, Text: "Paris."}}; !reflect.DeepEqual(got, want) {
		t.Errorf("sent %+v, want %+v", got, want)
	}
}

// An answer longer than a Telegram message arrives as several messages,
// each within the limit of 4096 UTF-16 units, that together are the
// answer. No character is cut in two.
func TestLongAnswerArrivesInParts(t *testing.T) {
	answer := strings.Repeat("a", 4095) + "😀" + strings.Repeat("b", 100)
	bot := newFakeBot(t)
	start(t, bot, newInstall(t, &fakeModel{answers: []string{answer}}))
	bot.say(owner, "Write a lot.")
	bot.waitFor(t, "two parts", func() bool { return len(bot.sent) == 2 })

	var joined strings.Builder
	for _, m := range bot.sentMessages() {
		if n := len(utf16.Encode([]rune(m.Text))); n > 4096 {
			t.Errorf("a part is %d UTF-16 units long", n)
		}
		joined.WriteString(m.Text)
	}
	if joined.String() != answer {
		t.Errorf("the parts joined differ from the answer")
	}
}

// After a 429, nothing is sent until retry_after has passed, so Telegram
// refuses only once.
func TestFloodLimitIsWaitedOut(t *testing.T) {
	bot := newFakeBot(t)
	bot.failSends("limit")
	start(t, bot, newInstall(t, &fakeModel{answers: []string{"Paris."}}))
	bot.say(owner, "Capital of France?")
	bot.waitFor(t, "the answer", func() bool { return len(bot.sent) == 1 })

	bot.mu.Lock()
	defer bot.mu.Unlock()
	if bot.tooMany != 1 {
		t.Errorf("Telegram refused %d sends with 429, want 1", bot.tooMany)
	}
}

// A reply to a command that Telegram refused with 429 is sent after the
// wait, and the replies keep the order of their commands.
func TestNoticeOutlastsFloodLimit(t *testing.T) {
	bot := newFakeBot(t)
	bot.failSends("limit")
	start(t, bot, newInstall(t, &fakeModel{}))
	bot.say(owner, "/stop")
	bot.say(owner, "/new")
	bot.waitFor(t, "both replies", func() bool { return len(bot.sent) == 2 })

	want := []sentMessage{{Chat: owner, Text: "Nothing to stop."}, {Chat: owner, Text: "New conversation."}}
	if got := bot.sentMessages(); !reflect.DeepEqual(got, want) {
		t.Errorf("sent %+v, want %+v", got, want)
	}
}

// When a later part of an answer may not have arrived, a restart sends
// that part again marked, and does not repeat the parts before it.
func TestOnlyTheUnconfirmedPartIsResent(t *testing.T) {
	answer := strings.Repeat("a", 5000)
	bot := newFakeBot(t)
	in := newInstall(t, &fakeModel{answers: []string{answer}})
	bot.failSends("", "drop")
	stop := start(t, bot, in)
	bot.say(owner, "Write a lot.")
	bot.waitFor(t, "the dropped second part", func() bool { return len(bot.sent) == 2 })
	stop()

	start(t, bot, in)
	bot.waitFor(t, "the second part sent again", func() bool { return len(bot.sent) == 3 })
	got := bot.sentMessages()
	if got[0].Text+got[1].Text != answer || got[2].Text != "[resent] "+got[1].Text {
		t.Errorf("sent %d, %d and %d bytes; want two parts of the answer, then the second marked", len(got[0].Text), len(got[1].Text), len(got[2].Text))
	}
}

// While the model writes, the owner sees the answer so far as a draft.
// The finished answer arrives as a message.
func TestDraftShowsAnswerWhileWritten(t *testing.T) {
	bot := newFakeBot(t)
	m := newStreamModel()
	start(t, bot, newInstall(t, m))
	bot.say(owner, "Capital of France?")

	m.pieces <- "Par"
	bot.waitFor(t, `a draft "Par"`, func() bool {
		return slices.Contains(bot.drafts, sentMessage{Chat: owner, Text: "Par"})
	})
	m.pieces <- "is."
	close(m.pieces)
	bot.waitFor(t, "the answer", func() bool { return len(bot.sent) == 1 })
	if got, want := bot.sentMessages(), []sentMessage{{Chat: owner, Text: "Paris."}}; !reflect.DeepEqual(got, want) {
		t.Errorf("sent %+v, want %+v", got, want)
	}
}

// A draft Telegram is slow to take does not hold up the model: it finishes
// its answer meanwhile, and the answer is sent once Telegram is back.
func TestSlowDraftDoesNotHoldUpModel(t *testing.T) {
	bot := newFakeBot(t)
	gate := make(chan struct{})
	bot.draftGate = gate
	m := newStreamModel()
	start(t, bot, newInstall(t, m))
	bot.say(owner, "Count.")

	m.pieces <- "1 "
	bot.waitFor(t, "a draft", func() bool { return len(bot.drafts) > 0 })
	for _, p := range []string{"2 ", "3 ", "4"} {
		m.pieces <- p
	}
	close(m.pieces)
	select {
	case <-m.answered:
	case <-time.After(10 * time.Second):
		t.Fatal("the model did not finish while a draft was stuck")
	}

	close(gate)
	bot.waitFor(t, "the answer", func() bool { return len(bot.sent) == 1 })
	if got := bot.sentMessages()[0].Text; got != "1 2 3 4" {
		t.Errorf("sent %q, want %q", got, "1 2 3 4")
	}
}

// /stop ends the run going on, and the owner reads that it stopped. With
// nothing going on, the owner reads that.
func TestStopEndsTheRun(t *testing.T) {
	bot := newFakeBot(t)
	m := newStreamModel()
	start(t, bot, newInstall(t, m))
	bot.say(owner, "Count forever.")
	m.pieces <- "1 2 3"
	bot.waitFor(t, "a draft", func() bool { return len(bot.drafts) > 0 })

	bot.say(owner, "/stop")
	bot.waitFor(t, "the run's end", func() bool { return len(bot.sent) == 1 })
	bot.say(owner, "/stop")
	bot.waitFor(t, "the second /stop's reply", func() bool { return len(bot.sent) == 2 })
	want := []sentMessage{{Chat: owner, Text: "Stopped."}, {Chat: owner, Text: "Nothing to stop."}}
	if got := bot.sentMessages(); !reflect.DeepEqual(got, want) {
		t.Errorf("sent %+v, want %+v", got, want)
	}
}

// /new waits until the earlier answers reached the owner, so none is
// skipped, and then starts a conversation without the earlier messages.
func TestNewStartsAFreshConversation(t *testing.T) {
	bot := newFakeBot(t)
	m := &fakeModel{answers: []string{"Paris.", "Hello."}}
	start(t, bot, newInstall(t, m))
	bot.failSends("refuse")
	bot.say(owner, "Capital of France?")
	bot.waitFor(t, "the first answer refused", func() bool { return bot.refused == 1 })

	bot.say(owner, "/new")
	bot.waitFor(t, "the answer and the refusal of /new", func() bool { return len(bot.sent) == 2 })
	got := bot.sentMessages()
	for _, want := range []string{"Paris.", "Earlier answers are still being sent. Send /new again once they arrive."} {
		if !slices.Contains(got, sentMessage{Chat: owner, Text: want}) {
			t.Errorf("sent %+v, want %q among them", got, want)
		}
	}

	bot.say(owner, "/new")
	bot.waitFor(t, "the switch", func() bool { return len(bot.sent) == 3 })
	bot.say(owner, "Hi.")
	bot.waitFor(t, "the new conversation's answer", func() bool { return len(bot.sent) == 4 })
	if got, want := bot.sentMessages()[2:], []sentMessage{{Chat: owner, Text: "New conversation."}, {Chat: owner, Text: "Hello."}}; !reflect.DeepEqual(got, want) {
		t.Errorf("sent %+v, want %+v", got, want)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if got := m.requests[1].Messages; !reflect.DeepEqual(got, []model.HistoryMessage{said("Hi.")}) {
		t.Errorf("the new conversation's first request held %+v, want only %q", got, "Hi.")
	}
}

// An answer that took several turns, because the model called tools in
// between, reaches the owner whole, as the draft showed it.
func TestAnswerHoldsEveryTurn(t *testing.T) {
	bot := newFakeBot(t)
	start(t, bot, newInstall(t, &fakeModel{answers: []string{"Here is the plan.", "Done."}, calls: 1}))
	bot.say(owner, "Plan it.")
	bot.waitFor(t, "the answer", func() bool { return len(bot.sent) == 1 })
	if got, want := bot.sentMessages()[0].Text, "Here is the plan.\n\nDone."; got != want {
		t.Errorf("sent %q, want %q", got, want)
	}
}

// The draft keeps the text of the turns before, and a retry starts over
// only its own turn's text.
func TestDraftKeepsEarlierTurns(t *testing.T) {
	l := newLive()
	events := make(chan durable.Event)
	go func() {
		for _, ev := range []durable.Event{
			durable.AttemptStarted{Turn: 1, Attempt: 1}, durable.Text{Delta: model.TextDelta{Text: "Here is the plan."}},
			durable.AttemptStarted{Turn: 2, Attempt: 1}, durable.Text{Delta: model.TextDelta{Text: "Do"}},
			durable.AttemptStarted{Turn: 2, Attempt: 2}, durable.Text{Delta: model.TextDelta{Text: "Done."}},
		} {
			events <- ev
		}
		close(events)
	}()
	l.readEvents(events)
	if got, _, _ := l.read(); got != "Here is the plan.\n\nDone." {
		t.Errorf("draft %q", got)
	}
}

// An answer of only spaces reaches the owner as an empty answer, which
// Telegram takes, and does not hold up the answers after it.
func TestBlankAnswerArrivesAsEmpty(t *testing.T) {
	bot := newFakeBot(t)
	start(t, bot, newInstall(t, &fakeModel{answers: []string{" \n ", "Paris."}}))
	bot.say(owner, "Say nothing.")
	bot.say(owner, "Capital of France?")
	bot.waitFor(t, "two answers", func() bool { return len(bot.sent) == 2 })
	want := []sentMessage{{Chat: owner, Text: "(empty answer)"}, {Chat: owner, Text: "Paris."}}
	if got := bot.sentMessages(); !reflect.DeepEqual(got, want) {
		t.Errorf("sent %+v, want %+v", got, want)
	}
}

// A message Telegram refuses for good is replaced by a note, which is sent
// as the message would have been, waits included, so the answers after
// it still arrive.
func TestMessageRefusedForGoodIsReplaced(t *testing.T) {
	bot := newFakeBot(t)
	bot.failSends("empty", "limit")
	start(t, bot, newInstall(t, &fakeModel{answers: []string{"Paris.", "Berlin."}}))
	bot.say(owner, "Capital of France?")
	bot.say(owner, "Capital of Germany?")
	bot.waitFor(t, "the second answer", func() bool {
		return slices.Contains(bot.sent, sentMessage{Chat: owner, Text: "Berlin."})
	})
	if got := bot.sentMessages(); !strings.Contains(got[0].Text, "Telegram refused") {
		t.Errorf("sent %+v, want a note on the refused message first", got)
	}
}

// With no owner set, answers waiting from before are kept for the owner
// rather than sent to nobody.
func TestNoOwnerKeepsAnswersWaiting(t *testing.T) {
	bot := newFakeBot(t)
	in := newInstall(t, &fakeModel{answers: []string{"Paris."}})
	bot.failSends(slices.Repeat([]string{"refuse"}, 100)...) // the answer waits
	stop := start(t, bot, in)
	bot.say(owner, "Capital of France?")
	bot.waitFor(t, "the answer refused", func() bool { return bot.refused > 0 })
	stop()

	bot.mu.Lock()
	bot.failures = nil
	bot.mu.Unlock()
	stop = startAs(t, bot, in, 0)
	time.Sleep(500 * time.Millisecond) // a sender would have tried by now
	stop()

	start(t, bot, in)
	bot.waitFor(t, "the answer", func() bool { return len(bot.sent) == 1 })
	if got := bot.sentMessages()[0].Text; !strings.HasSuffix(got, "Paris.") {
		t.Errorf("sent %q, want the answer", got)
	}
}

// /new right after /new starts another conversation, although the sender
// has had nothing to deliver from the first new one.
func TestNewTwice(t *testing.T) {
	bot := newFakeBot(t)
	start(t, bot, newInstall(t, &fakeModel{answers: []string{"Paris."}}))
	bot.say(owner, "Capital of France?")
	bot.waitFor(t, "the answer", func() bool { return len(bot.sent) == 1 })
	bot.say(owner, "/new")
	bot.waitFor(t, "the first switch", func() bool { return len(bot.sent) == 2 })
	bot.say(owner, "/new")
	bot.waitFor(t, "the second switch", func() bool { return len(bot.sent) == 3 })
	if got := bot.sentMessages()[2].Text; got != "New conversation." {
		t.Errorf("the second /new got %q", got)
	}
}

// A message the owner sent while a run went on, and that the run never
// took because it was stopped, is named in the run's outcome.
func TestDroppedMessageIsReported(t *testing.T) {
	bot := newFakeBot(t)
	m := newStreamModel()
	start(t, bot, newInstall(t, m))
	bot.say(owner, "Count forever.")
	m.pieces <- "1 2 3"
	bot.waitFor(t, "a draft", func() bool { return len(bot.drafts) > 0 })
	bot.say(owner, "And in French?")
	bot.say(owner, "/stop")
	bot.waitFor(t, "the run's end", func() bool { return len(bot.sent) == 1 })
	if got := bot.sentMessages()[0].Text; !strings.HasPrefix(got, "Stopped.") || !strings.Contains(got, "And in French?") {
		t.Errorf("sent %q, want it stopped and naming the message the run never took", got)
	}
}

// Only a message that is a command and nothing else is one. Other text
// that starts with a command goes to the conversation.
func TestTextAfterACommandGoesToTheModel(t *testing.T) {
	texts := []string{"/new@otherbot hello", "/stop@IonaBot\u00a0please", "/new@"}
	bot := newFakeBot(t)
	m := &fakeModel{answers: []string{"ok", "ok", "ok"}}
	start(t, bot, newInstall(t, m))
	for i, text := range texts {
		bot.say(owner, text)
		bot.waitFor(t, "an answer to "+text, func() bool { return len(bot.sent) == i+1 })
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.requests) != len(texts) {
		t.Errorf("the model was asked %d times, want %d", len(m.requests), len(texts))
	}
}

// A message that may have arrived stays marked as a possible repeat when
// Telegram refuses the marked copy for a while.
func TestResentMarkSurvivesARefusal(t *testing.T) {
	bot := newFakeBot(t)
	bot.failSends("drop", "limit")
	start(t, bot, newInstall(t, &fakeModel{answers: []string{"Paris."}}))
	bot.say(owner, "Capital of France?")
	bot.waitFor(t, "the answer sent again", func() bool { return len(bot.sent) == 2 })
	want := []sentMessage{{Chat: owner, Text: "Paris."}, {Chat: owner, Text: "[resent] Paris."}}
	if got := bot.sentMessages(); !reflect.DeepEqual(got, want) {
		t.Errorf("sent %+v, want %+v", got, want)
	}
}

// A run that failed because the plan's usage ran out tells the owner why,
// and where to see the usage.
func TestUsageLimitFailureLinksUsage(t *testing.T) {
	bot := newFakeBot(t)
	limit := &model.Error{HTTPStatus: 429, Code: "subscription_sharing_usage_limit_exceeded"}
	start(t, bot, newInstall(t, &fakeModel{failWith: limit}))
	bot.say(owner, "Capital of France?")
	bot.waitFor(t, "the failure", func() bool { return len(bot.sent) == 1 })

	got := bot.sentMessages()[0].Text
	if !strings.Contains(got, limit.Error()) || !strings.Contains(got, model.UsageURL) {
		t.Errorf("sent %q, want it to hold %q and %q", got, limit.Error(), model.UsageURL)
	}
}

// A draft of an answer too long for one message never starts over: past
// the first part it stays at that part, marked as going on.
func TestLongDraftDoesNotRewind(t *testing.T) {
	bot := newFakeBot(t)
	m := newStreamModel()
	start(t, bot, newInstall(t, m))
	bot.say(owner, "Write a lot.")
	first, rest := strings.Repeat("a", 4000), strings.Repeat("b", 500)
	m.pieces <- first
	bot.waitFor(t, "a draft", func() bool { return len(bot.drafts) > 0 })
	m.pieces <- rest
	bot.waitFor(t, "a draft past the first part", func() bool {
		return strings.HasSuffix(bot.drafts[len(bot.drafts)-1].Text, "…")
	})
	close(m.pieces)
	bot.waitFor(t, "the answer", func() bool { return len(bot.sent) == 2 })

	bot.mu.Lock()
	defer bot.mu.Unlock()
	for _, d := range bot.drafts {
		if !strings.HasPrefix(first+rest, strings.TrimSuffix(d.Text, "…")) {
			t.Errorf("a draft of %d bytes is not the start of the answer", len(d.Text))
		}
	}
}
