package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Write writes a whole file. Running it twice writes the same bytes, but a
// crash may have cut it off after another call changed the file, so it is
// not declared replay-safe.
var Write = Tool{
	Name: "write",
	Description: "Write a file, replacing what it held. A relative path is relative to the working directory. " +
		"Missing directories are created.",
	Parameters: json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string"},
			"content": {"type": "string"}
		},
		"required": ["path", "content"],
		"additionalProperties": false
	}`),
	Replay: Unsafe,
	Keep:   Head,
	Run:    runWrite,
}

func runWrite(ctx context.Context, env Env, args json.RawMessage, out io.Writer) error {
	var a struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decode(args, &a); err != nil {
		return err
	}
	if a.Path == "" {
		return errors.New("path is empty")
	}
	path := resolve(env, a.Path)
	unlock := lockFile(path)
	defer unlock()

	// A cancel that came while the call waited for the lock stops it here,
	// before it changes anything.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// Not O_TRUNC: the file is emptied only once it is known to be regular.
	// An existing file keeps its permissions.
	f, err := openRegular(path, a.Path, os.O_WRONLY|os.O_CREATE)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := replace(f, []byte(a.Content)); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "wrote %d bytes to %s\n", len(a.Content), a.Path)
	return err
}

// Edit replaces one piece of text in a file. After it has run once, the old
// text is gone and a second run fails, so it is not replay-safe.
var Edit = Tool{
	Name: "edit",
	Description: "Replace old_text with new_text in a file. old_text must occur in the file exactly once, " +
		"so include enough of the text around it to make it unique. A relative path is relative to the working directory.",
	Parameters: json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string"},
			"old_text": {"type": "string"},
			"new_text": {"type": "string"}
		},
		"required": ["path", "old_text", "new_text"],
		"additionalProperties": false
	}`),
	Replay: Unsafe,
	Keep:   Head,
	Run:    runEdit,
}

func runEdit(ctx context.Context, env Env, args json.RawMessage, out io.Writer) error {
	var a struct {
		Path    string `json:"path"`
		OldText string `json:"old_text"`
		NewText string `json:"new_text"`
	}
	if err := decode(args, &a); err != nil {
		return err
	}
	switch {
	case a.Path == "":
		return errors.New("path is empty")
	case a.OldText == "":
		return errors.New("old_text is empty")
	}
	path := resolve(env, a.Path)
	unlock := lockFile(path)
	defer unlock()

	f, err := openRegular(path, a.Path, os.O_RDWR)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	text := string(data)
	i := strings.Index(text, a.OldText)
	switch {
	case i < 0:
		return fmt.Errorf("old_text does not occur in %s", a.Path)
	// Searching from i+1, not from the end of the match, also finds a
	// second match that overlaps the first, which strings.Count skips.
	case strings.Contains(text[i+1:], a.OldText):
		return fmt.Errorf("old_text occurs more than once in %s; include more of the text around it", a.Path)
	}
	edited := text[:i] + a.NewText + text[i+len(a.OldText):]
	if err := ctx.Err(); err != nil {
		return err // as in write: the last moment before the file changes
	}
	if err := replace(f, []byte(edited)); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "edited %s\n", a.Path)
	return err
}

// openRegular opens path with flag and returns an error unless it is a
// regular file; name is the path as the model gave it. A FIFO or a device
// can block in Open or Read, where a cancel cannot reach, and hold the
// conversation's lock; bash can still use one. O_NONBLOCK keeps Open from
// blocking, and the check is on the opened file, so the path cannot be
// swapped for a FIFO between the two.
func openRegular(path, name string, flag int) (*os.File, error) {
	f, err := os.OpenFile(path, flag|syscall.O_NONBLOCK, 0o644)
	if errors.Is(err, syscall.ENXIO) {
		// A FIFO opened write-only with no reader.
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", name)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// replace makes f hold exactly data.
func replace(f *os.File, data []byte) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err := f.WriteAt(data, 0)
	return err
}
