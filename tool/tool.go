package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sync"

	"github.com/avienor/durable-agent/model"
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
	Head Keep = iota
	Tail
)

type Env struct {
	Dir string // the conversation's working directory; relative paths resolve against it
}

type Tool struct {
	Name        string
	Description string
	Parameters  json.RawMessage // a JSON schema in strict form; see model.ToolSpec
	Replay      Replay
	Keep        Keep

	// Run writes output to out as it goes, and returns an error to make the
	// result an error result. It must return soon after ctx is cancelled, and
	// only after any process it started has stopped.
	Run func(ctx context.Context, env Env, args json.RawMessage, out io.Writer) error
}

func (t Tool) Spec() model.ToolSpec {
	return model.ToolSpec{Name: t.Name, Description: t.Description, Parameters: t.Parameters}
}

func Coding() []Tool {
	return []Tool{Read, Bash, Write, Edit}
}

func decode(args json.RawMessage, v any) error {
	d := json.NewDecoder(bytes.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func resolve(env Env, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(env.Dir, path)
}

var files struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func lockFile(path string) (unlock func()) {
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
