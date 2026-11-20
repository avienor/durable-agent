package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avienor/iona/internal/durable"
	"github.com/avienor/iona/internal/model"
)

const (
	owner    int64 = 51234567
	stranger int64 = 99887766
)

// fakeBot is the Bot API over HTTP. It keeps each update until a getUpdates
// asks with a higher offset, as Telegram does, and records what was sent.
type fakeBot struct {
	srv *httptest.Server

	mu           sync.Mutex
	updates      []json.RawMessage // not yet confirmed, in order
	ids          []int64           // their update_ids
	nextID       int64
	nextMsg      int64
	confirmed    int64 // the highest offset a getUpdates asked with
	sent         []sentMessage
	all          map[int64]json.RawMessage // every update said, by update_id
	failures     []string                  // how the next sendMessages fail: "refuse", "drop" or "limit"
	tooMany      int                       // sends refused with 429
	refused      int                       // sends refused with 500
	limitedUntil time.Time                 // sends before it are refused with 429
	drafts       []sentMessage             // sendMessageDraft calls
	draftGate    chan struct{}             // if not nil, sendMessageDraft answers once it is closed
	changed      chan struct{}             // closed and replaced on every change
}

type sentMessage struct {
	Chat int64
	Text string
}

// streamModel answers one turn, writing each piece it is given as soon as
// it gets it, and finishes when pieces is closed.
type streamModel struct {
	pieces   chan string
	answered chan struct{} // closed when the answer is finished
}

func newStreamModel() *streamModel {
	return &streamModel{pieces: make(chan string), answered: make(chan struct{})}
}

func (s *streamModel) Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error) {
	var all strings.Builder
	answer := func(reason model.StopReason) model.Message {
		return model.Message{Role: model.RoleAssistant, Model: req.Model, StopReason: reason, Content: []model.Part{model.Text{Text: all.String()}}}
	}
	for {
		var p string
		var ok bool
		select {
		case p, ok = <-s.pieces:
		case <-ctx.Done():
			return answer(model.StopAborted), ctx.Err()
		}
		if !ok {
			break
		}
		if err := onText(model.TextDelta{Text: p}); err != nil {
			return answer(model.StopAborted), err
		}
		all.WriteString(p)
	}
	close(s.answered)
	return answer(model.Stop), nil
}

func newFakeBot(t *testing.T) *fakeBot {
	t.Helper()
	b := &fakeBot{nextID: 100, nextMsg: 1, all: map[int64]json.RawMessage{}, changed: make(chan struct{})}
	b.srv = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.srv.Close)
	return b
}

// say queues a text message from user in their private chat and returns
// its update_id.
func (b *fakeBot) say(user int64, text string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextID
	b.nextID++
	msg := b.nextMsg
	b.nextMsg++
	u, _ := json.Marshal(map[string]any{
		"update_id": id,
		"message": map[string]any{
			"message_id": msg,
			"from":       map[string]any{"id": user, "is_bot": false, "first_name": "x"},
			"chat":       map[string]any{"id": user, "type": "private"},
			"date":       1,
			"text":       text,
		},
	})
	b.updates = append(b.updates, u)
	b.ids = append(b.ids, id)
	b.all[id] = u
	b.notify()
	return id
}

// replay queues update id again, as Telegram does for an update that a
// crash kept from being confirmed.
func (b *fakeBot) replay(id int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.updates = append(b.updates, b.all[id])
	b.ids = append(b.ids, id)
	b.notify()
}

// failSends makes the next sendMessages fail, one for each of how:
// "refuse" answers ok:false, and "drop" closes the connection after
// Telegram took the message.
func (b *fakeBot) failSends(how ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = append(b.failures, how...)
}

func (b *fakeBot) notify() {
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *fakeBot) serve(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	body, _ := io.ReadAll(r.Body)
	var req map[string]json.RawMessage
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	switch method {
	case "getUpdates":
		var offset int64
		json.Unmarshal(req["offset"], &offset)
		reply(w, b.getUpdates(r.Context(), offset))
	case "sendMessageDraft":
		var m sentMessage
		json.Unmarshal(req["chat_id"], &m.Chat)
		json.Unmarshal(req["text"], &m.Text)
		b.mu.Lock()
		b.drafts = append(b.drafts, m)
		gate := b.draftGate
		b.notify()
		b.mu.Unlock()
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
			}
		}
		reply(w, true)
	case "sendMessage":
		var m sentMessage
		json.Unmarshal(req["chat_id"], &m.Chat)
		json.Unmarshal(req["text"], &m.Text)
		b.mu.Lock()
		var fail string
		switch {
		case m.Chat != owner:
			fail = "nochat" // only the owner ever wrote to the bot
		case strings.TrimSpace(m.Text) == "":
			fail = "empty" // Telegram refuses it for good
		case time.Now().Before(b.limitedUntil):
			fail = "limit"
		case len(b.failures) > 0:
			fail, b.failures = b.failures[0], b.failures[1:]
		}
		switch fail {
		case "limit":
			b.limitedUntil = time.Now().Add(limitFor * time.Second)
			b.tooMany++
		case "refuse", "empty", "nochat":
			b.refused++
		default:
			b.sent = append(b.sent, m)
		}
		b.notify()
		b.mu.Unlock()
		switch fail {
		case "refuse":
			refuse(w, map[string]any{"ok": false, "error_code": 500, "description": "Internal Server Error"})
		case "empty":
			refuse(w, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: message text is empty"})
		case "nochat":
			refuse(w, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: chat not found"})
		case "limit":
			refuse(w, map[string]any{"ok": false, "error_code": 429, "description": "Too Many Requests: retry after 2", "parameters": map[string]any{"retry_after": limitFor}})
		case "drop":
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		default:
			reply(w, map[string]any{"message_id": 1, "date": 1, "chat": map[string]any{"id": m.Chat, "type": "private"}})
		}
	default:
		http.Error(w, "unknown method "+method, http.StatusNotFound)
	}
}

// limitFor is the retry_after, in seconds, of the fake's flood limit.
const limitFor = 2

func refuse(w http.ResponseWriter, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(body["error_code"].(int))
	json.NewEncoder(w).Encode(body)
}

// getUpdates confirms every update below offset and returns the first one
// left, waiting a little for one to arrive.
func (b *fakeBot) getUpdates(ctx context.Context, offset int64) []json.RawMessage {
	deadline := time.After(50 * time.Millisecond)
	for {
		b.mu.Lock()
		if offset > b.confirmed {
			b.confirmed = offset
			b.notify()
		}
		for len(b.ids) > 0 && b.ids[0] < offset {
			b.ids, b.updates = b.ids[1:], b.updates[1:]
			b.notify()
		}
		if len(b.updates) > 0 {
			u := b.updates[0]
			b.mu.Unlock()
			return []json.RawMessage{u}
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-changed:
		case <-deadline:
			return []json.RawMessage{}
		case <-ctx.Done():
			return []json.RawMessage{}
		}
	}
}

func reply(w http.ResponseWriter, result any) {
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

// waitFor waits until cond, called with b locked, holds.
func (b *fakeBot) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		b.mu.Lock()
		ok, changed := cond(), b.changed
		b.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-changed:
		case <-timeout:
			b.mu.Lock()
			defer b.mu.Unlock()
			t.Fatalf("waited 10s for %s; sent %+v, confirmed below %d", what, b.sent, b.confirmed)
		}
	}
}

// waitConfirmed waits until every update queued so far is confirmed.
func (b *fakeBot) waitConfirmed(t *testing.T) {
	t.Helper()
	b.waitFor(t, "every update to be confirmed", func() bool { return len(b.ids) == 0 })
}

func (b *fakeBot) sentMessages() []sentMessage {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.sent)
}

// fakeModel answers each turn with the next scripted answer, or fails it
// with failWith if that is set.
type fakeModel struct {
	mu       sync.Mutex
	answers  []string
	calls    int // the first calls answers also call a tool, so a turn follows
	failWith error
	requests []model.Request
}

func (f *fakeModel) Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	if f.failWith != nil || len(f.answers) == 0 {
		f.mu.Unlock()
		err := f.failWith
		if err == nil {
			err = fmt.Errorf("fake model: no answer left for request %d", len(f.requests))
		}
		return model.Message{Role: model.RoleAssistant, Model: req.Model, StopReason: model.StopError}, err
	}
	a := f.answers[0]
	f.answers = f.answers[1:]
	msg := model.Message{Role: model.RoleAssistant, Model: req.Model, StopReason: model.Stop, Content: []model.Part{model.Text{Text: a}}}
	if f.calls > 0 {
		f.calls--
		msg.Content = append(msg.Content, model.ToolCall{ID: fmt.Sprint("c", len(f.requests)), Name: "nothing", Arguments: "{}"})
	}
	f.mu.Unlock()
	if err := onText(model.TextDelta{Text: a}); err != nil {
		msg.StopReason = model.StopAborted
		return msg, err
	}
	return msg, nil
}

// install is an Iona directory: its harness and the Telegram state file.
type install struct {
	dir string
	h   *durable.Harness
}

func newInstall(t *testing.T, m durable.Model) install {
	t.Helper()
	dir := t.TempDir()
	h, err := durable.Open(dir, m, durable.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return install{dir: dir, h: h}
}

// start runs Run against bot until stop is called or the test ends, and
// fails the test if Run returns an error.
func start(t *testing.T, bot *fakeBot, in install) (stop func()) {
	t.Helper()
	return startAs(t, bot, in, owner)
}

// startAs is start with the given owner_id.
func startAs(t *testing.T, bot *fakeBot, in install, owner int64) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Token:     "t0k3n",
			Owner:     owner,
			Harness:   in.h,
			Model:     "gpt-a",
			StateFile: filepath.Join(in.dir, "telegram.json"),
			apiURL:    bot.srv.URL,
			pace:      time.Millisecond,
			Log:       t.Output(),
		})
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Run: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("Run did not return 10s after its context was cancelled")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}
