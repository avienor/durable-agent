package tool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// Read reads a text file. Reading has no effect, so a call cut off by a
// crash runs again.
var Read = Tool{
	Name: "read",
	Description: "Read a text file. A relative path is relative to the working directory. " +
		"You see at most 2000 lines or 50 KiB; to read further, set offset (the first line to read, counting from 1) " +
		"and limit (how many lines). Leave both null to read from the start.",
	Parameters: json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string"},
			"offset": {"type": ["integer", "null"]},
			"limit": {"type": ["integer", "null"]}
		},
		"required": ["path", "offset", "limit"],
		"additionalProperties": false
	}`),
	Replay: Safe,
	Keep:   Head,
	Run:    runRead,
}

func runRead(ctx context.Context, env Env, args json.RawMessage, out io.Writer) error {
	var a struct {
		Path   string `json:"path"`
		Offset *int   `json:"offset"`
		Limit  *int   `json:"limit"`
	}
	if err := decode(args, &a); err != nil {
		return err
	}
	first, last := 1, -1 // last -1: to the end
	switch {
	case a.Path == "":
		return errors.New("path is empty")
	case a.Offset != nil && *a.Offset < 1:
		return fmt.Errorf("offset %d is before the first line, 1", *a.Offset)
	case a.Limit != nil && *a.Limit < 1:
		return fmt.Errorf("limit %d reads no lines", *a.Limit)
	}
	if a.Offset != nil {
		first = *a.Offset
	}
	if a.Limit != nil {
		last = first + *a.Limit - 1
	}

	path := resolve(env, a.Path)
	// A FIFO or a device can block in Open or Read, where a cancel cannot
	// reach, and hold the conversation's lock; bash can still cat one.
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", a.Path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	if head, _ := r.Peek(8 << 10); bytes.IndexByte(head, 0) >= 0 {
		return fmt.Errorf("%s is not a text file", a.Path)
	}

	line := 1
	inLine := false // line has started: a piece of it has been read
	for last < 0 || line <= last {
		if err := ctx.Err(); err != nil {
			return err
		}
		// ReadSlice hands back a long line in pieces, so a file with one
		// huge line does not have to fit in memory.
		chunk, err := r.ReadSlice('\n')
		if line >= first {
			if _, werr := out.Write(chunk); werr != nil {
				return werr
			}
		}
		switch {
		case len(chunk) > 0 && chunk[len(chunk)-1] == '\n':
			line, inLine = line+1, false
		case len(chunk) > 0:
			inLine = true
		}
		if errors.Is(err, io.EOF) {
			have := line - 1
			if inLine {
				have = line // a last line without a newline
			}
			if a.Offset != nil && first > have {
				return fmt.Errorf("%s has %d lines, so there is no line %d", a.Path, have, first)
			}
			return nil
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
	}
	return nil
}
