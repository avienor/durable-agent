// Package durable runs conversations with the model and stores them, so that
// a crash loses nothing the user has seen. Every change is a commit, and a
// caller is given text only after the commit that holds it.
//
// A run goes on from turn to turn while the model calls tools. Each call's
// intent is committed before the tool runs, so a call that a crash cut off is
// found again: it runs again if its tool is replay-safe, and otherwise the
// model is told it was interrupted.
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
	"github.com/avienor/iona/internal/tool"
)

var (
	// ErrNotFound means no conversation has the ID.
	ErrNotFound = errors.New("no conversation")

	// ErrUnfinishedRun means a crash cut off the conversation's last run.
	// Resume finishes it; until then the conversation takes no question.
	ErrUnfinishedRun = errors.New("unfinished run")

	// errInterrupted is the failure of an attempt that a crash cut off.
	errInterrupted = errors.New("interrupted: the process stopped before the attempt ended")

	// What the model is told about a call that did not run to its end.
	errCallInterrupted = errors.New("interrupted: Iona stopped while this call ran, so it may have had part of its effect")
	errCallAborted     = errors.New("aborted: the user stopped the run")
	errCallNotRun      = errors.New("not run: the answer that asked for it did not finish")
)

// Model is the part of model.Client the harness uses. Tests pass a fake.
type Model interface {
	Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error)
}

// Config is what a harness runs with, chosen by its caller.
type Config struct {
	Tools []tool.Tool // the tools the model may call

	// Dir is where tools run for a conversation that has no directory yet:
	// a new one, or one stored before tools existed. A conversation keeps
	// its directory, so later runs use it wherever they are started.
	Dir string

	// MaxTurns is stored with each run Ask starts; a run that reaches it
	// ends with an error. 0 means no limit.
	MaxTurns int
}

// Harness keeps conversations in a directory, normally ~/.iona:
//
//	iona.db          conversations, runs, attempts, tool calls and their output
//	locks/<id>.lock  held while a process runs that conversation
type Harness struct {
	db    *sql.DB
	dir   string
	model Model
	cfg   Config
	tools map[string]tool.Tool // by name
	specs []model.ToolSpec     // cfg.Tools, as the model is told of them

	// The clock, which tests replace.
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

// Open opens the database in dir, creating both on first use, and asks m for
// answers. Open does not call m, so a harness that only reads needs no
// sign-in.
func Open(dir string, m Model, cfg Config) (*Harness, error) {
	if cfg.MaxTurns < 0 {
		return nil, fmt.Errorf("turn limit %d is negative", cfg.MaxTurns)
	}
	tools := map[string]tool.Tool{}
	var specs []model.ToolSpec
	for _, t := range cfg.Tools {
		switch _, dup := tools[t.Name]; {
		case t.Name == "" || t.Run == nil:
			return nil, fmt.Errorf("tool %q has no name or no Run", t.Name)
		case dup:
			return nil, fmt.Errorf("two tools are named %q", t.Name)
		}
		tools[t.Name] = t
		specs = append(specs, t.Spec())
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := openDB(filepath.Join(dir, "iona.db"))
	if err != nil {
		return nil, err
	}
	return &Harness{db: db, dir: dir, model: m, cfg: cfg, tools: tools, specs: specs, now: time.Now, sleep: sleep}, nil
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

// Output receives what a run shows. Every field may be nil. They are called
// on the calling goroutine, each after the commit that holds what it is
// given. An error from any of them ends the run.
type Output struct {
	// Begin reports that an attempt is about to send its request. attempt
	// counts from 1 in each turn.
	Begin func(id ID, attempt int) error
	Text  func(model.TextDelta) error

	Call   func(model.ToolCall) error          // a call is about to run
	Output func(callID, text string) error     // output a running call wrote
	Result func(model.ToolResultMessage) error // a call's result, as the model reads it
}

// Ask stores q as a new run of its conversation and runs it to its end.
// Once q is stored, Ask returns the conversation's ID even when the run
// fails. err is nil exactly when the model finished its answer.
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
	return id, h.drive(ctx, id, r, out)
}

// Resume finishes the conversation's unfinished run: one that a crash cut
// off, or one whose process died while it waited to retry. A cut-off attempt
// counts as failed, and a cut-off tool call runs again only if its tool is
// replay-safe. found is false when there is nothing to resume, such as a run
// the user aborted.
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

	r, found, err := h.openRun(id)
	if err != nil || !found {
		return false, err
	}
	if err := h.adoptDir(h.db, id); err != nil {
		return true, err
	}
	// We hold the lock, so whatever the run left open, a crash cut off.
	if err := h.recover(r); err != nil {
		return true, err
	}
	return true, h.drive(ctx, id, r, out)
}

// Conversation is a stored conversation, as Read returns it.
type Conversation struct {
	ID   ID
	Dir  string // where its tools run; empty if it has not run any
	Runs []Run
}

// Run is the turns that answered the user's inputs, from the first input
// until the model finished an answer or the run ended without one.
type Run struct {
	Model      string           // the slug asked
	StopReason model.StopReason // empty while the run is unfinished
	Failure    string           // why it ended with error, when no attempt says
	Turns      []Turn
	Dropped    []model.Message // inputs never sent: the run ended without an answer before they joined
}

// Turn is one response from the model: the inputs that joined just before
// it, the attempts to get it, and the tool calls in it.
type Turn struct {
	Inputs   []model.Message // user messages, in the order they were sent
	Attempts []Attempt       // only the last one went to the model
	Calls    []Call          // the last attempt's calls, in order
}

// Attempt is one request for a turn.
type Attempt struct {
	Answer  model.Message // what arrived; its StopReason is empty while the attempt is open
	Failure string        // why the attempt did not stop; empty if it did or is open
}

// Call is a tool call and what became of it.
type Call struct {
	Call   model.ToolCall
	Output tool.Output              // its last run's output, as stored
	Result *model.ToolResultMessage // nil while it has none
}

// Answer returns the run's answer: the last attempt of its last turn, ended
// the way the run ended. It is false while the run is unfinished.
func (r Run) Answer() (model.Message, bool) {
	if r.StopReason == "" || len(r.Turns) == 0 {
		return model.Message{}, false
	}
	attempts := r.Turns[len(r.Turns)-1].Attempts
	msg := attempts[len(attempts)-1].Answer
	msg.StopReason = r.StopReason
	return msg, true
}
