package telegram

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/avienor/iona/internal/model"
)

// The owner's message reaches the model and its answer reaches the owner's
// chat. A stranger's message is confirmed, so Telegram stops sending it,
// and gets no answer.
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
	if len(m.requests) != 1 || !reflect.DeepEqual(m.requests[0].Messages, []model.HistoryMessage{model.UserText("Capital of France?")}) {
		t.Errorf("model requests %+v, want one asking %q", m.requests, "Capital of France?")
	}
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
