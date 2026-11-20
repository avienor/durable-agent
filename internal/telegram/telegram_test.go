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
