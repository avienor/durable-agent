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
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/avienor/iona/internal/model"
)

var (
	// ErrNotFound means no conversation has the ID.
	ErrNotFound = errors.New("no conversation")

	// ErrUnfinishedRun means a crash cut off the conversation's last run.
	// Resume finishes it; until then the conversation takes no question.
	ErrUnfinishedRun = errors.New("unfinished run")

	// errInterrupted is the failure of an attempt that a crash cut off.
	errInterrupted = errors.New("interrupted: the process stopped before the attempt ended")
)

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

	// The clock, which tests replace.
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

// Open opens the database in dir, creating both on first use, and asks m for
// answers. Open does not call m, so a harness that only reads needs no
// sign-in.
func Open(dir string, m Model) (*Harness, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := openDB(filepath.Join(dir, "iona.db"))
	if err != nil {
		return nil, err
	}
	return &Harness{db: db, dir: dir, model: m, now: time.Now, sleep: sleep}, nil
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
	} else if err := exists(h.db, id); err != nil {
		return ID{}, err // before lock, which would create a lock file
	}
	unlock, err := h.lock(id)
	if err != nil {
		return ID{}, err
	}
	defer unlock()

	r, err := h.accept(id, create, q)
	if err != nil {
		return ID{}, err
	}
	return id, h.turn(ctx, id, r, 1, out)
}

// Resume finishes the conversation's unfinished run: one that a crash cut
// off, or one whose process died while it waited to retry. A cut-off
// attempt counts as failed. found is false when there is nothing to resume,
// such as a run the user aborted.
//
// Resume can itself crash at any point and be run again: each step is
// committed, and the next Resume goes on from the last one.
func (h *Harness) Resume(ctx context.Context, id ID, out Output) (found bool, err error) {
	if err := exists(h.db, id); err != nil {
		return false, err // before lock, which would create a lock file
	}
	unlock, err := h.lock(id)
	if err != nil {
		return false, err
	}
	defer unlock()

	r, last, found, err := h.unfinished(id)
	if err != nil || !found {
		return false, err
	}
	if !last.ended {
		// We hold the lock, so the process that started the attempt is gone.
		msg := model.Message{Role: model.RoleAssistant, Model: r.model, StopReason: model.StopError}
		at, retry := h.retryAt(last.n, msg, errInterrupted)
		if err := h.endAttempt(r, last.n, msg, errInterrupted, at); err != nil {
			return true, err
		}
		if !retry {
			return true, fmt.Errorf("gave up after %d attempts: %w", last.n, errInterrupted)
		}
		last.retryAt, last.failure = at, errInterrupted.Error()
	}
	if err := h.next(ctx, r, last.n, last.retryAt, errors.New(last.failure)); err != nil {
		return true, err
	}
	return true, h.turn(ctx, id, r, last.n+1, out)
}

// Conversation is a stored conversation, as Read returns it.
type Conversation struct {
	ID   ID
	Runs []Run
}

// Run is one question and the attempts to answer it.
type Run struct {
	Question   model.Message
	Model      string           // the slug asked
	StopReason model.StopReason // empty while the run is unfinished
	Attempts   []Attempt
}

// Attempt is one request for a run's answer.
type Attempt struct {
	Answer  model.Message // the text that arrived; its StopReason is empty while the attempt is open
	Failure string        // why the attempt did not stop; empty if it did or is open
}

// Answer returns the run's answer: its last attempt, ended the way the run
// ended. It is false while the run is unfinished.
func (r Run) Answer() (model.Message, bool) {
	if r.StopReason == "" || len(r.Attempts) == 0 {
		return model.Message{}, false
	}
	msg := r.Attempts[len(r.Attempts)-1].Answer
	msg.StopReason = r.StopReason
	return msg, true
}

// turn runs r's one turn from attempt n, which has started, until the run
// ends. Each attempt's end is committed before the next one starts, so a
// crash at any point leaves a state resume can go on from.
func (h *Harness) turn(ctx context.Context, id ID, r run, n int, out Output) error {
	history, err := h.history(id, r)
	if err != nil {
		return err
	}
	for ; ; n++ {
		msg, err := h.attempt(ctx, id, r, n, history, out)
		at, retry := h.retryAt(n, msg, err)
		if serr := h.endAttempt(r, n, msg, err, at); serr != nil {
			return errors.Join(err, serr)
		}
		if !retry {
			return err
		}
		if err := h.next(ctx, r, n, at, err); err != nil {
			return err
		}
	}
}

// next waits until at, then starts attempt n+1 of r. A cancel during the
// wait ends the run as aborted instead. failure is why attempt n failed.
func (h *Harness) next(ctx context.Context, r run, n int, at time.Time, failure error) error {
	if err := h.wait(ctx, at); err != nil {
		aborted := fmt.Errorf("answer aborted while waiting to retry: %w (last failure: %w)", err, failure)
		if serr := h.abortRun(r); serr != nil {
			return errors.Join(aborted, serr)
		}
		return aborted
	}
	return h.startAttempt(r, n+1)
}

// attempt sends the request for attempt n of r. Each delta is committed
// before out sees it; if the commit fails, the turn stops.
func (h *Harness) attempt(ctx context.Context, id ID, r run, n int, history []model.HistoryMessage, out Output) (model.Message, error) {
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
