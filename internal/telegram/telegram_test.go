package telegram

import (
	"reflect"
	"testing"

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
