package appserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/avienor/iona/internal/durable"
	"github.com/avienor/iona/internal/model"
)

// script answers each turn with the deltas the test sends on the channel
// it hands over on turns, until the test closes that channel or the run is
// stopped.
type script struct{ turns chan chan model.TextDelta }

func (s script) Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error) {
	msg := model.Message{Role: model.RoleAssistant, Model: req.Model, StopReason: model.Stop}
	var text strings.Builder
	answer := func() []model.Part { return []model.Part{model.Text{Text: text.String()}} }
	var deltas chan model.TextDelta
	select {
	case deltas = <-s.turns:
	case <-ctx.Done():
		msg.StopReason = model.StopAborted
		return msg, context.Cause(ctx)
	}
	for {
		select {
		case d, ok := <-deltas:
			if !ok {
				msg.Content = answer()
				return msg, nil
			}
			text.WriteString(d.Text)
			if err := onText(d); err != nil {
				msg.StopReason, msg.Content = model.StopError, answer()
				return msg, err
			}
		case <-ctx.Done():
			msg.StopReason, msg.Content = model.StopAborted, answer()
			return msg, context.Cause(ctx)
		}
	}
}

// serve starts Iona's app server on a new conversation stored in dir, and
// returns its address and the script its model follows.
func serve(t *testing.T, dir string) (addr string, s script) {
	t.Helper()
	s = script{turns: make(chan chan model.TextDelta)}
	h, err := durable.Open(dir, s, durable.Config{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := h.Open(durable.ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, ln, h, c) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
		if err := c.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		h.Close()
	})
	return ln.Addr().String(), s
}

// phone is the app's end of one connection. It builds its view from the
// frames as the app does: a run frame replaces its run, and a text frame
// appends to its answer.
type phone struct {
	t         *testing.T
	conn      *websocket.Conn
	runs      map[int]runView
	responses map[string]response
}

func dial(t *testing.T, addr string) *phone {
	t.Helper()
	conn, _, err := websocket.Dial(context.Background(), "ws://"+addr+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return &phone{t: t, conn: conn, runs: map[int]runView{}, responses: map[string]response{}}
}

func (p *phone) request(id, method string, params any) {
	p.t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		p.t.Fatal(err)
	}
	frame, err := json.Marshal(request{ID: id, Method: method, Params: raw})
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.conn.Write(context.Background(), websocket.MessageText, frame); err != nil {
		p.t.Fatal(err)
	}
}

// until reads frames into the view until done holds, for at most 10s.
func (p *phone) until(done func(*phone) bool) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for !done(p) {
		_, data, err := p.conn.Read(ctx)
		if err != nil {
			p.t.Fatalf("read: %v; view %+v", err, p.runs)
		}
		var head struct {
			ID    *string `json:"id"`
			Event string  `json:"event"`
		}
		if err := json.Unmarshal(data, &head); err != nil {
			p.t.Fatalf("frame %s: %v", data, err)
		}
		switch {
		case head.ID != nil:
			var r response
			mustDecode(p.t, data, &r)
			p.responses[r.ID] = r
		case head.Event == "run":
			var f runFrame
			mustDecode(p.t, data, &f)
			p.runs[f.Run.Ordinal] = f.Run
		case head.Event == "text":
			var f textFrame
			mustDecode(p.t, data, &f)
			p.appendText(f)
		default:
			p.t.Fatalf("unknown frame %s", data)
		}
	}
}

func (p *phone) appendText(f textFrame) {
	run, ok := p.runs[f.Run]
	if !ok {
		p.t.Fatalf("text for run %d, which the view lacks: %+v", f.Run, f)
	}
	for i, r := range run.Rows {
		if r.Type == "answer" && r.Turn == f.Turn && r.Attempt == f.Attempt {
			for len(r.Parts) <= f.Part {
				r.Parts = append(r.Parts, "")
			}
			r.Parts[f.Part] += f.Text
			run.Rows[i] = r
			return
		}
	}
	p.t.Fatalf("text for an answer run %d lacks: %+v", f.Run, f)
}

func mustDecode(t *testing.T, data []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("frame %s: %v", data, err)
	}
}

// ended reports whether run n is in the view and has ended.
func ended(n int) func(*phone) bool {
	return func(p *phone) bool { r, ok := p.runs[n]; return ok && r.Stop != "" }
}

// answer returns the text of the last answer of run n in the view.
func (p *phone) answer(n int) string {
	var text string
	for _, r := range p.runs[n].Rows {
		if r.Type == "answer" {
			text = strings.Join(r.Parts, "")
		}
	}
	return text
}

// closeStatus reads frames until the connection closes, and returns the
// status Iona closed it with.
func (p *phone) closeStatus() websocket.StatusCode {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		if _, _, err := p.conn.Read(ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

// breakStore makes every read of the conversation in dir fail, as a
// failing disk would, until the function it returns mends it.
func breakStore(t *testing.T, dir string) (mend func()) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "iona.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE conversations RENAME TO hidden`); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := db.Exec(`ALTER TABLE hidden RENAME TO conversations`); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
}

func feed(s script, deltas ...string) chan model.TextDelta {
	turn := make(chan model.TextDelta)
	s.turns <- turn
	for _, d := range deltas {
		turn <- model.TextDelta{Text: d}
	}
	return turn
}

// A message the app sends is confirmed, starts a run, and its answer
// streams into the app's view.
func TestSendStreamsAnswer(t *testing.T) {
	addr, s := serve(t, t.TempDir())
	p := dial(t, addr)
	sent := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	p.request("1", "send", sendParams{Key: "k1", Text: "Capital of France?", Sent: sent})
	close(feed(s, "Pa", "ris"))
	p.until(ended(1))
	p.until(func(p *phone) bool { _, ok := p.responses["1"]; return ok })

	if r := p.responses["1"]; r.Error != "" || r.Result == nil {
		t.Errorf("response = %+v, want a result", r)
	}
	want := runView{Ordinal: 1, Stop: "stop", Rows: []row{
		{Type: "input", Key: "k1", Text: "Capital of France?", Sent: &sent, State: "joined"},
		{Type: "answer", Turn: 1, Attempt: 1, Parts: []string{"Paris"}},
	}}
	got := p.runs[1]
	if got.Rows[0].Sent != nil {
		utc := got.Rows[0].Sent.UTC()
		got.Rows[0].Sent = &utc
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("run 1 = %+v,\nwant %+v", got, want)
	}
}

// An app that connects again while an answer streams gets the answer so
// far, then the rest, with no text twice and none missing.
func TestReconnectMidAnswer(t *testing.T) {
	addr, s := serve(t, t.TempDir())
	first := dial(t, addr)
	first.request("1", "send", sendParams{Key: "k1", Text: "Capital of France?"})
	turn := feed(s, "Pa")
	first.until(func(p *phone) bool { return p.answer(1) == "Pa" })
	first.conn.CloseNow()

	second := dial(t, addr)
	turn <- model.TextDelta{Text: "ri"}
	turn <- model.TextDelta{Text: "s"}
	close(turn)
	second.until(ended(1))
	if got := second.answer(1); got != "Paris" {
		t.Errorf("the second connection shows %q, want %q", got, "Paris")
	}
}

// The app stops a run, and its view shows the run aborted with the text
// that arrived.
func TestAbortStopsRun(t *testing.T) {
	addr, s := serve(t, t.TempDir())
	p := dial(t, addr)
	p.request("1", "send", sendParams{Key: "k1", Text: "Count to a million."})
	feed(s, "1, 2")
	p.until(func(p *phone) bool { return p.answer(1) == "1, 2" })
	p.request("2", "abort", nil)
	p.until(ended(1))
	if r := p.runs[1]; r.Stop != "aborted" || p.answer(1) != "1, 2" {
		t.Errorf("run 1 = %+v, want aborted with %q", r, "1, 2")
	}
}

// A Text whose delta is already in a connection's first view is not sent to
// it again. The delta commits before its event reaches the hub, so a view
// read in between holds it. The hub is driven by hand here, since over a
// socket that moment is too short to hit.
func TestTextInViewIsNotSentAgain(t *testing.T) {
	s := script{turns: make(chan chan model.TextDelta)}
	h, err := durable.Open(t.TempDir(), s, durable.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	c, err := h.Open(durable.ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Send(durable.Input{Text: "Capital of France?", Key: "k1"}); err != nil {
		t.Fatal(err)
	}
	go feed(s, "Pa")
	var held durable.Text
	for ev := range c.Events() {
		if tx, ok := ev.(durable.Text); ok {
			held = tx
			break
		}
	}

	b := &hub{h: h, c: c, clients: map[*client]bool{}, open: 1}
	cl := &client{out: make(chan []byte, queued), marks: map[place]int{}}
	if err := b.admit(cl); err != nil {
		t.Fatal(err)
	}
	b.text(held)
	close(cl.out)
	var frames []string
	for data := range cl.out {
		frames = append(frames, string(data))
	}
	if len(frames) != 1 || !strings.Contains(frames[0], `"parts":["Pa"]`) {
		t.Errorf("frames = %v, want only the view, which holds %q", frames, "Pa")
	}
}

// A phone that connects while the store cannot be read is closed, and the
// run and the phones already connected go on.
func TestUnreadableStoreClosesOnlyTheJoiningPhone(t *testing.T) {
	dir := t.TempDir()
	addr, s := serve(t, dir)
	first := dial(t, addr)
	first.request("1", "send", sendParams{Key: "k1", Text: "Capital of France?"})
	turn := feed(s, "Pa")
	first.until(func(p *phone) bool { return p.answer(1) == "Pa" })

	mend := breakStore(t, dir)
	second := dial(t, addr)
	if got := second.closeStatus(); got != websocket.StatusInternalError {
		t.Errorf("joining phone closed with %v, want %v", got, websocket.StatusInternalError)
	}
	mend()
	turn <- model.TextDelta{Text: "ris"}
	close(turn)
	first.until(ended(1))
	if got := first.answer(1); got != "Paris" {
		t.Errorf("first phone's answer = %q, want %q", got, "Paris")
	}
}

// When the store cannot be read after a run changed, every phone is closed,
// since its view is out of date, and Iona goes on serving. A phone that
// connects again sees the run as it went on.
func TestUnreadableStoreAfterEventClosesEveryPhone(t *testing.T) {
	dir := t.TempDir()
	addr, s := serve(t, dir)
	p := dial(t, addr)
	p.request("1", "send", sendParams{Key: "k1", Text: "Capital of France?"})
	turn := feed(s, "Pa")
	p.until(func(p *phone) bool { return p.answer(1) == "Pa" })

	mend := breakStore(t, dir)
	turn <- model.TextDelta{Text: "ris"}
	close(turn)
	if got := p.closeStatus(); got != websocket.StatusInternalError {
		t.Errorf("phone closed with %v, want %v", got, websocket.StatusInternalError)
	}
	mend()
	again := dial(t, addr)
	again.until(ended(1))
	if got := again.answer(1); got != "Paris" {
		t.Errorf("answer after reconnecting = %q, want %q", got, "Paris")
	}
}
