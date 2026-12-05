// Package durable runs conversations with the model and stores them, so that
// a crash loses nothing the user has seen. Every change is a commit, and a
// caller is given text only after the commit that holds it.
//
// Each call's intent is committed before the tool runs, so a call that a
// crash cut off is found again: it runs again if its tool is replay-safe,
// and otherwise the model is told it was interrupted.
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

	"github.com/avienor/durable-agent/model"
	"github.com/avienor/durable-agent/tool"
)

var (
	ErrNotFound = errors.New("no conversation")

	errInterrupted = errors.New("interrupted: the process stopped before the attempt ended")

	errCallInterrupted = errors.New("interrupted: durable-agent stopped while this call ran, so it may have had part of its effect")
	errCallAborted     = errors.New("aborted: the user stopped the run")
	errCallNotRun      = errors.New("not run: the answer that asked for it did not finish")
)

// Model sends each piece of text to onText as it arrives, returns the
// message with whatever arrived and a stop reason, and wraps a failure that
// may pass in model.ErrBrokenStream or model.ErrBusy, so the harness asks
// again. The message's parts are model.Text and model.ToolCall values.
type Model interface {
	Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error)
}

type Config struct {
	// Instructions go with every request. A conversation does not keep
	// them, so changed text reaches its next turn.
	Instructions string

	Tools []tool.Tool

	// Dir is where tools run for a conversation that has no directory yet:
	// a new one, or one stored before tools existed. A conversation keeps
	// its directory, so later runs use it wherever they are started.
	Dir string

	// MaxTurns is stored with each run Send starts; a run that reaches it
	// ends with an error. 0 means no limit.
	MaxTurns int

	// ContextWindow returns how many tokens a model reads at once. A run
	// compacts once a turn's tokens near it. Nil turns that off, and so does
	// an error, for the run that got it.
	ContextWindow func(ctx context.Context, model string) (int, error)

	// Efforts returns the efforts a model takes, which Open checks a
	// conversation's effort against. Nil checks none.
	Efforts func(ctx context.Context, model string) ([]model.Effort, error)
}

type Harness struct {
	db    *sql.DB
	dir   string
	model Model
	cfg   Config
	tools map[string]tool.Tool
	specs []model.ToolSpec

	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration, wake <-chan struct{}) (woke bool, err error)
}

// Open opens the database in dir, creating both on first use. Open does not
// call m, so a harness that only reads needs no sign-in.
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
	db, err := openDB(filepath.Join(dir, "conversations.db"), func() error { return noneRunning(dir) })
	if err != nil {
		return nil, err
	}
	return &Harness{db: db, dir: dir, model: m, cfg: cfg, tools: tools, specs: specs, now: time.Now, sleep: sleep}, nil
}

// Close closes the database. Call it after every other call has returned.
func (h *Harness) Close() error {
	return h.db.Close()
}

// ID names a conversation. The zero ID names none: Open uses it to start a
// new conversation.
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

type Conversation struct {
	ID   ID
	Dir  string // where its tools run
	Runs []Run
}

// Window picks the runs Read returns: those from the run numbered From, and
// of those the Last newest. The zero Window picks every run.
type Window struct{ From, Last int }

// Run is the turns that answered the user's inputs, from the first input
// until the model finished an answer or the run ended without one.
type Run struct {
	Ordinal    int              // its place in the conversation, counting from 1
	Model      string           // the slug asked
	Effort     model.Effort     // empty when the server chose
	StopReason model.StopReason // empty while the run is unfinished
	Failure    string           // why it ended with error, when no attempt says
	Turns      []Turn
	Waiting    []Input // inputs stored but not yet joined, while the run is unfinished
	Dropped    []Input // inputs never sent: the run failed or was aborted before they joined

	// Compactions are the summaries the run asked for, in order.
	Compactions []Compaction
}

// Compaction is a summary that later requests send in place of the turns
// before the ones it kept. Read still returns every turn it covers.
type Compaction struct {
	Reason   CompactionReason
	Focus    string    // what the user asked the summary to keep, or empty
	Before   int       // the index in Run.Turns of the turn after it; len(Turns) if none came
	Attempts []Attempt // its requests for the summary; only the last one can have stopped
}

// CompactionReason is what started a compaction.
type CompactionReason string

const (
	CompactManual    CompactionReason = "manual"    // the user sent an Input with Compact
	CompactThreshold CompactionReason = "threshold" // a turn's tokens neared the context window
	CompactOverflow  CompactionReason = "overflow"  // a request did not fit in the context window
)

// Summary returns the summary, and false while there is none: the
// compaction is going on, failed or was aborted.
func (c Compaction) Summary() (string, bool) {
	if len(c.Attempts) == 0 {
		return "", false
	}
	last := c.Attempts[len(c.Attempts)-1].Answer
	if last.StopReason != model.Stop {
		return "", false
	}
	return last.Text(), true
}

// Turn is one response from the model: the inputs that joined just before
// it, the attempts to get it, and the tool calls in it.
type Turn struct {
	Inputs   []Input // in the order they were sent
	Attempts []Attempt
	Calls    []Call // the last attempt's calls, in order
}

type Attempt struct {
	Answer  model.Message // what arrived; its StopReason is empty while the attempt is open
	Failure string        // why the attempt did not stop; empty if it did or is open
	Kind    FailureKind
	Seq     int // the Seq of the last Text in Answer; 0 before the first
}

type Call struct {
	Call   model.ToolCall
	Output tool.Output // its last run's output, as stored
	Result *model.ToolResultMessage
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
