package tool

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/avienor/durable-agent/model"
)

// The most of a call's output that is stored and that the model reads.
const (
	MaxBytes = 50 << 10
	MaxLines = 2000
)

// Output is a call's output, bounded: at most MaxBytes and MaxLines of it,
// from the end Keep names, and how much was dropped.
type Output struct {
	Text         string
	Keep         Keep
	DroppedLines int
	DroppedBytes int
}

// Buffer is not safe for concurrent use.
type Buffer struct {
	keep    Keep
	buf     []byte
	full    bool
	dropped Output
	endsMid bool
}

func NewBuffer(keep Keep) *Buffer {
	return &Buffer{keep: keep}
}

// Write never fails.
func (b *Buffer) Write(p []byte) (int, error) {
	switch {
	case len(p) == 0:
	case b.full:
		b.drop(p)
	default:
		b.buf = append(b.buf, p...)
		if b.keep == Head {
			b.cutHead()
		} else {
			b.cutTail()
		}
	}
	return len(p), nil
}

func (b *Buffer) cutHead() {
	cut := len(b.buf)
	if n := nthNewline(b.buf, MaxLines); n >= 0 {
		cut = n + 1
	}
	if cut > MaxBytes {
		cut = MaxBytes
		if i := bytes.LastIndexByte(b.buf[:MaxBytes], '\n'); i >= 0 {
			cut = i + 1
		}
	}
	if cut == len(b.buf) {
		return
	}
	b.drop(b.buf[cut:])
	b.buf = b.buf[:cut:cut]
	b.full = true
}

func (b *Buffer) cutTail() {
	cut := 0
	lines := bytes.Count(b.buf, []byte{'\n'})
	if len(b.buf) > 0 && b.buf[len(b.buf)-1] != '\n' {
		lines++
	}
	if extra := lines - MaxLines; extra > 0 {
		cut = nthNewline(b.buf, extra) + 1
	}
	if over := len(b.buf) - MaxBytes; over > cut {
		cut = over
		if i := bytes.IndexByte(b.buf[over-1:], '\n'); i >= 0 && over+i < len(b.buf) {
			cut = over + i
		}
	}
	if cut == 0 {
		return
	}
	b.drop(b.buf[:cut])
	// Copy, so the dropped bytes do not stay in memory behind the slice.
	b.buf = append([]byte(nil), b.buf[cut:]...)
}

func (b *Buffer) drop(p []byte) {
	b.dropped.DroppedLines += bytes.Count(p, []byte{'\n'})
	b.dropped.DroppedBytes += len(p)
	b.endsMid = p[len(p)-1] != '\n'
}

func (b *Buffer) Output() Output {
	o := b.dropped
	o.Text, o.Keep = string(b.buf), b.keep
	if b.endsMid {
		o.DroppedLines++
	}
	return o
}

func nthNewline(p []byte, n int) int {
	at := -1
	for range n {
		i := bytes.IndexByte(p[at+1:], '\n')
		if i < 0 {
			return -1
		}
		at += i + 1
	}
	return at
}

// Result returns what the model reads for call. Notes from durable-agent come after
// the output in a <harness> block, since the API has no field for them.
func Result(call model.ToolCall, out Output, err error) model.ToolResultMessage {
	var notes []string
	if out.DroppedBytes > 0 {
		end := "end"
		if out.Keep == Tail {
			end = "start"
		}
		notes = append(notes, fmt.Sprintf("[warn] output truncated: %d lines (%d bytes) dropped from the %s", out.DroppedLines, out.DroppedBytes, end))
	}
	if err != nil {
		notes = append(notes, "[error] "+err.Error())
	}

	text := out.Text
	if len(notes) > 0 {
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		text += "<harness>\n" + strings.Join(notes, "\n") + "\n</harness>"
	}
	if text == "" {
		text = "(no output)"
	}
	return model.ToolResultMessage{CallID: call.ID, Name: call.Name, Text: text, IsError: err != nil}
}
