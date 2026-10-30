// Package tool defines what a tool is to Iona, what the model reads of a
// call's output, and the four built-in tools: read, bash, write and edit.
// The durable layer runs whatever tools its caller passes in; this package
// does not run them durably (ADR-0001).
package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sync"

	"github.com/avienor/iona/internal/model"
)

// Replay says whether a call cut off by a crash may run again with the same
// arguments. The zero value is Unsafe, so a tool that declares nothing is
// never run twice.
type Replay int

const (
	Unsafe Replay = iota // a second run may do something the first did not
	Safe                 // a second run leaves the same state as one run
)

func (r Replay) String() string {
	if r == Safe {
		return "safe"
	}
	return "unsafe"
}

// Keep says which end of a long output the model reads.
type Keep int

const (
	Head Keep = iota // the start, as for a file
	Tail             // the end, as for a command's log
)

// Env is what a call runs in.
type Env struct {
	Dir string // the conversation's working directory; relative paths resolve against it
}

// Tool is a tool the model may call.
type Tool struct {
	Name        string
	Description string
	Parameters  json.RawMessage // a JSON schema in strict form; see model.ToolSpec
	Replay      Replay
	Keep        Keep

	// Run runs one call. It writes output to out as it goes, and returns an
	// error to make the result an error result. It must return soon after
	// ctx is cancelled, and only after any process it started has stopped.
	Run func(ctx context.Context, env Env, args json.RawMessage, out io.Writer) error
}

// Spec declares t to the model.
func (t Tool) Spec() model.ToolSpec {
	return model.ToolSpec{Name: t.Name, Description: t.Description, Parameters: t.Parameters}
}

// Coding returns the four built-in tools, as pi's CodingTools does.
func Coding() []Tool {
	return []Tool{Read, Bash, Write, Edit}
}

// decode reads a call's arguments into v. The model writes them against a
// strict schema, but a tool still refuses arguments it does not know.
func decode(args json.RawMessage, v any) error {
	d := json.NewDecoder(bytes.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// resolve returns path as the call means it: relative to env.Dir unless it
// is absolute. It cleans ".." by the path's text, as pi does, so after a
// symlink "link/../f" names a different file than bash would open.
func resolve(env Env, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(env.Dir, path)
}

// files serializes write and edit on one file within this process, so two
// parallel calls on the same file cannot both read it and then each write
// over the other's change. It is not a lock against bash or other processes,
// as in pi.
var files struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// lockFile locks path, which resolve returned, and returns the unlock.
func lockFile(path string) (unlock func()) {
	// "f" and its absolute path are one file: path is relative when env.Dir
	// is empty. A symlink and its target are one file too. A path that does
	// not exist yet is its own key, and so is each hard link to one file.
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	files.mu.Lock()
	if files.locks == nil {
		files.locks = map[string]*sync.Mutex{}
	}
	l, ok := files.locks[path]
	if !ok {
		l = new(sync.Mutex)
		files.locks[path] = l
	}
	files.mu.Unlock()
	l.Lock()
	return l.Unlock
}
