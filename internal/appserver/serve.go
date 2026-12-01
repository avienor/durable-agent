// Package appserver serves the owner's conversation to the Android app over
// WebSocket connections, in the frames of ADR-0018.
package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/avienor/iona/internal/durable"
)

const (
	// viewRuns is how many of the newest runs a connection is sent first.
	viewRuns = 20
	// queued is how many frames a connection may lag behind before it is
	// closed. Its next connection starts from the current view.
	queued = 1024
	// writeTimeout closes a connection that stopped taking frames.
	writeTimeout = 10 * time.Second
	// unreadable is the reason a connection is closed when the hub cannot
	// read the view to send it.
	unreadable = "Iona could not read the conversation"
	// requestLimit is the most bytes the app may send in one request; the
	// connection closes on a longer one. The app checks its messages
	// against the same number, REQUEST_LIMIT in Wire.kt.
	requestLimit = 1 << 20
)

// Serve serves conversation c, which h holds, to the app over WebSocket
// connections on ln, until ctx ends or c's events end. Serve must be the
// only reader of c.Events. It does not close c.
func Serve(ctx context.Context, ln net.Listener, h *durable.Harness, c *durable.Conv) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	b := &hub{
		h: h, c: c,
		join: make(chan *client), leave: make(chan *client), done: make(chan struct{}),
		clients: map[*client]bool{},
	}
	srv := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { b.serveConn(ctx, w, r) }),
		ReadHeaderTimeout: 10 * time.Second,
	}
	served := make(chan error, 1)
	go func() {
		served <- srv.Serve(ln)
		cancel()
	}()

	err := b.run(ctx)
	close(b.done)
	for cl := range b.clients {
		b.drop(cl)
		cl.conn.CloseNow()
	}
	srv.Close()
	if serr := <-served; !errors.Is(serr, http.ErrServerClosed) {
		err = errors.Join(err, serr)
	}
	return err
}

// hub is the one goroutine that takes c's events, reads the store, and
// decides each connection's frames. Nothing else touches its fields.
type hub struct {
	h *durable.Harness
	c *durable.Conv

	join, leave chan *client
	done        chan struct{} // closed once run has returned

	clients map[*client]bool
	// open is the first run that may still change: the last run read, if
	// it had not ended, or the one after it.
	open int
}

// place names an attempt in a run, as durable.Text does.
type place struct{ run, turn, attempt int }

// client is one connection. The hub owns out and marks.
type client struct {
	conn *websocket.Conn
	out  chan []byte // frames the hub queued; write sends them
	// marks holds, for each attempt of a run that had not ended when the
	// connection was last sent that run, the Seq its frame held. A Text at
	// or below it is already in the app's view.
	marks map[place]int
}

func (b *hub) run(ctx context.Context) error {
	conv, err := b.read(durable.Window{Last: 1})
	if err != nil {
		return err
	}
	b.open = 1
	if len(conv.Runs) > 0 {
		b.open = conv.Runs[0].Ordinal
	}
	for {
		select {
		case ev, ok := <-b.c.Events():
			if !ok {
				return nil
			}
			if err := b.handle(ev); err != nil {
				// Every view may now miss the change. Each app connects
				// again and starts from the current view (ADR-0018).
				log.Printf("appserver: %v; closing every connection", err)
				for cl := range b.clients {
					b.shut(cl, websocket.StatusInternalError, unreadable)
				}
			}
		case cl := <-b.join:
			if err := b.admit(cl); err != nil {
				log.Printf("appserver: %v; closing the new connection", err)
				b.shut(cl, websocket.StatusInternalError, unreadable)
			}
		case cl := <-b.leave:
			b.drop(cl)
		case <-ctx.Done():
			return nil
		}
	}
}

// read reads the runs w picks; a conversation not stored yet has none.
func (b *hub) read(w durable.Window) (durable.Conversation, error) {
	conv, err := b.h.Read(b.c.ID(), w)
	if errors.Is(err, durable.ErrNotFound) {
		return durable.Conversation{}, nil
	}
	return conv, err
}

// handle passes a Text on, and for any other event sends every connection
// the runs that may have changed. The app does not show tool output as it
// is written, so CallOutput is left out.
func (b *hub) handle(ev durable.Event) error {
	switch ev := ev.(type) {
	case durable.Text:
		b.text(ev)
		return nil
	case durable.CallOutput:
		return nil
	}
	conv, err := b.read(durable.Window{From: b.open})
	if err != nil {
		return err
	}
	for _, r := range conv.Runs {
		for cl := range b.clients {
			b.sendRun(cl, r)
		}
	}
	if n := len(conv.Runs); n > 0 {
		last := conv.Runs[n-1]
		b.open = last.Ordinal
		if last.StopReason != "" {
			b.open++
		}
	}
	return nil
}

// admit adds cl to the connections the hub serves and sends it the newest
// runs.
func (b *hub) admit(cl *client) error {
	b.clients[cl] = true
	conv, err := b.read(durable.Window{Last: viewRuns})
	if err != nil {
		return err
	}
	for _, r := range conv.Runs {
		b.sendRun(cl, r)
	}
	return nil
}

func (b *hub) sendRun(cl *client, r durable.Run) {
	for i, t := range r.Turns {
		k := place{r.Ordinal, i + 1, len(t.Attempts)}
		if r.StopReason == "" {
			cl.marks[k] = t.Attempts[len(t.Attempts)-1].Seq
		} else {
			delete(cl.marks, k)
		}
	}
	b.push(cl, runFrame{Event: "run", Run: view(r)})
}

func (b *hub) text(ev durable.Text) {
	f := textFrame{Event: "text", Run: ev.Run, Turn: ev.Turn, Attempt: ev.Attempt, Part: ev.Delta.Part, Text: ev.Delta.Text}
	for cl := range b.clients {
		if ev.Seq > cl.marks[place{ev.Run, ev.Turn, ev.Attempt}] {
			b.push(cl, f)
		}
	}
}

// push queues frame for cl, and closes cl if its queue is full: the hub
// never waits on a connection, so a slow one cannot hold up a run.
func (b *hub) push(cl *client, frame any) {
	if !b.clients[cl] {
		return
	}
	data, err := json.Marshal(frame)
	if err != nil {
		panic(fmt.Sprintf("encode %T: %v", frame, err)) // every frame type encodes
	}
	select {
	case cl.out <- data:
	default:
		b.shut(cl, websocket.StatusTryAgainLater, "the app fell behind")
	}
}

// shut stops serving cl and closes its connection with code and reason.
func (b *hub) shut(cl *client, code websocket.StatusCode, reason string) {
	b.drop(cl)
	go cl.conn.Close(code, reason)
}

func (b *hub) drop(cl *client) {
	if b.clients[cl] {
		delete(b.clients, cl)
		close(cl.out)
	}
}

// serveConn serves one connection: write sends what the hub queues, and
// read answers the app's requests until the connection ends.
func (b *hub) serveConn(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept has answered the request
	}
	defer conn.CloseNow()
	conn.SetReadLimit(requestLimit)
	cl := &client{conn: conn, out: make(chan []byte, queued), marks: map[place]int{}}
	select {
	case b.join <- cl:
	case <-b.done:
		return
	}
	go cl.write(ctx)
	cl.read(ctx, b.c)
	select {
	case b.leave <- cl:
	case <-b.done:
	}
}

func (cl *client) write(ctx context.Context) {
	for data := range cl.out {
		if err := cl.send(ctx, data); err != nil {
			cl.conn.CloseNow()
			return
		}
	}
}

func (cl *client) send(ctx context.Context, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return cl.conn.Write(ctx, websocket.MessageText, data)
}

func (cl *client) read(ctx context.Context, c *durable.Conv) {
	for {
		_, data, err := cl.conn.Read(ctx)
		if err != nil {
			return
		}
		resp, err := json.Marshal(answer(c, data))
		if err != nil {
			panic(fmt.Sprintf("encode response: %v", err))
		}
		if err := cl.send(ctx, resp); err != nil {
			return
		}
	}
}

// answer carries out one request and returns its response.
func answer(c *durable.Conv, data []byte) response {
	var req request
	if err := json.Unmarshal(data, &req); err != nil {
		return response{Error: "not a request: " + err.Error()}
	}
	if err := carryOut(c, req); err != nil {
		return response{ID: req.ID, Error: err.Error()}
	}
	return response{ID: req.ID, Result: &struct{}{}}
}

func carryOut(c *durable.Conv, req request) error {
	switch req.Method {
	case "send":
		var p sendParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fmt.Errorf("send: %w", err)
		}
		if p.Key == "" || p.Text == "" {
			return errors.New("send needs a key and a text")
		}
		_, err := c.Send(durable.Input{Text: p.Text, Key: p.Key, Sent: p.Sent})
		return err
	case "abort":
		return c.Abort()
	default:
		return fmt.Errorf("unknown method %q", req.Method)
	}
}
