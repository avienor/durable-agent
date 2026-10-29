// Package durable runs conversations with the model and stores them, so that
// a crash loses nothing the user has seen. Every change is a commit, and a
// caller is given text only after the commit that holds it.
package durable

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/avienor/iona/internal/model"
)

// ErrNotFound means no conversation has the ID.
var ErrNotFound = errors.New("no conversation")

// Model is the part of model.Client the harness uses. Tests pass a fake.
type Model interface {
	Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error)
}

// Harness keeps conversations in a directory, normally ~/.iona:
//
//	iona.db          conversations, runs, attempts and their text
//	locks/<id>.lock  held while a process runs that conversation
type Harness struct {
	db    *sql.DB
	dir   string
	model Model
	now   func() time.Time // tests replace it
}

// Open opens the database in dir, creating it on first use, and asks m for
// answers. Open does not call m, so a harness that only reads needs no
// sign-in.
func Open(dir string, m Model) (*Harness, error) {
	db, err := openDB(filepath.Join(dir, "iona.db"))
	if err != nil {
		return nil, err
	}
	return &Harness{db: db, dir: dir, model: m, now: time.Now}, nil
}

// Close closes the database. Call it after every other call has returned.
func (h *Harness) Close() error {
	return h.db.Close()
}

// ID names a conversation. The zero ID names none: Question uses it to start
// a new conversation.
type ID struct{ s string }

func newID() ID {
	var b [16]byte
	rand.Read(b[:]) // never fails: since Go 1.24 it crashes rather than return an error
	return ID{hex.EncodeToString(b[:])}
}

// ParseID reads an ID as String writes it: 32 lowercase hex digits.
func ParseID(s string) (ID, error) {
	if len(s) != 32 || strings.Trim(s, "0123456789abcdef") != "" {
		return ID{}, fmt.Errorf("%q is not a conversation ID", s)
	}
	return ID{s}, nil
}

func (id ID) String() string { return id.s }

// Question is one user input to a conversation.
type Question struct {
	Conversation ID // the zero ID starts a new conversation
	Text         string
	Model        string // the slug to ask
}

// Output receives what a run shows. Both fields may be nil. They are called
// on the calling goroutine, each after the commit that holds what it is
// given. An error from either ends the run.
type Output struct {
	Begin func(id ID, attempt int) error // an attempt is about to send its request
	Text  func(model.TextDelta) error
}

// Ask stores q as a new run of its conversation and runs it. Once q is
// stored, Ask returns the conversation's ID even when the run fails. err is
// nil exactly when the model finished its answer.
func (h *Harness) Ask(ctx context.Context, q Question, out Output) (ID, error) {
	if q.Text == "" || q.Model == "" {
		return ID{}, errors.New("a question needs text and a model")
	}
	id, create := q.Conversation, false
	if id == (ID{}) {
		id, create = newID(), true
	}
	r, err := h.accept(id, create, q)
	if err != nil {
		return ID{}, err
	}
	return id, h.turn(ctx, id, r, out)
}

// turn runs r's one turn and records how it ended.
func (h *Harness) turn(ctx context.Context, id ID, r run, out Output) error {
	history, err := h.history(id, r)
	if err != nil {
		return err
	}
	const n = 1 // until retries arrive, a turn has one attempt
	msg, err := h.attempt(ctx, id, r, n, history, out)
	if serr := h.endAttempt(r, n, msg, err); serr != nil {
		return errors.Join(err, serr)
	}
	return err
}

// attempt sends the request for attempt n of r. Each delta is committed
// before out sees it; if the commit fails, the turn stops.
func (h *Harness) attempt(ctx context.Context, id ID, r run, n int, history []model.Message, out Output) (model.Message, error) {
	if out.Begin != nil {
		if err := out.Begin(id, n); err != nil {
			return model.Message{Role: model.RoleAssistant, Model: r.model, StopReason: model.StopError}, err
		}
	}
	seq := 0
	return h.model.Turn(ctx, model.Request{Model: r.model, Messages: history}, func(d model.TextDelta) error {
		seq++
		if err := h.appendDelta(r, n, seq, d); err != nil {
			return err
		}
		if out.Text == nil {
			return nil
		}
		return out.Text(d)
	})
}
