package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/avienor/iona/internal/model"
)

// lines returns n lines "line 1\n" ... "line n\n".
func lines(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

// fill writes s to a new buffer in pieces of size n, as a pipe would.
func fill(keep Keep, s string, n int) Output {
	b := NewBuffer(keep)
	for len(s) > 0 {
		k := min(n, len(s))
		b.Write([]byte(s[:k]))
		s = s[k:]
	}
	return b.Output()
}

func TestBuffer(t *testing.T) {
	long := strings.Repeat("x", MaxBytes+10)
	tests := []struct {
		name  string
		keep  Keep
		in    string
		text  string
		lines int
		bytes int
	}{
		{"short head", Head, "a\nb", "a\nb", 0, 0},
		{"short tail", Tail, "a\nb", "a\nb", 0, 0},
		{"head keeps the first lines", Head, lines(2005), lines(2000), 5, len(lines(2005)) - len(lines(2000))},
		{"tail keeps the last lines", Tail, lines(2005), strings.TrimPrefix(lines(2005), lines(5)), 5, len(lines(5))},
		{"head cuts a long first line", Head, long + "\nnext\n", long[:MaxBytes], 2, 16},
		{"tail keeps the end of a long last line", Tail, "first\n" + long, long[10:], 2, 16},
		{"tail keeps the end of a long last line that ends", Tail, "first\n" + long + "\n", long[11:] + "\n", 2, 17},
		{"tail counts an unfinished last line", Tail, lines(2001) + "tail", strings.TrimPrefix(lines(2001), lines(2)) + "tail", 2, len(lines(2))},
		{"head counts an unfinished last line", Head, lines(2000) + "tail", lines(2000), 1, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Any way the output arrives, the buffer ends the same.
			for _, n := range []int{1, 7, 4096, len(tt.in)} {
				got := fill(tt.keep, tt.in, n)
				if got.Text != tt.text || got.DroppedLines != tt.lines || got.DroppedBytes != tt.bytes || got.Keep != tt.keep {
					t.Fatalf("in pieces of %d: kept %d bytes, dropped %d lines and %d bytes; want %d bytes, %d lines, %d bytes",
						n, len(got.Text), got.DroppedLines, got.DroppedBytes, len(tt.text), tt.lines, tt.bytes)
				}
			}
		})
	}
}

func TestBufferStaysBounded(t *testing.T) {
	b := NewBuffer(Tail)
	chunk := []byte(strings.Repeat("y", 1000) + "\n")
	for range 10_000 {
		b.Write(chunk)
	}
	o := b.Output()
	if len(o.Text) > MaxBytes || strings.Count(o.Text, "\n") > MaxLines {
		t.Errorf("kept %d bytes and %d lines", len(o.Text), strings.Count(o.Text, "\n"))
	}
	if o.DroppedBytes+len(o.Text) != 10_000*len(chunk) {
		t.Errorf("dropped %d and kept %d bytes of %d", o.DroppedBytes, len(o.Text), 10_000*len(chunk))
	}
}

func TestResult(t *testing.T) {
	call := model.ToolCall{ID: "c1", Name: "bash"}
	tests := []struct {
		name string
		out  Output
		err  error
		want string
	}{
		{"plain", Output{Text: "ok\n"}, nil, "ok\n"},
		{"empty", Output{}, nil, "(no output)"},
		{"error", Output{Text: "boom"}, fmt.Errorf("exit code 2"), "boom\n<harness>\n[error] exit code 2\n</harness>"},
		{"truncated tail", Output{Text: "end\n", Keep: Tail, DroppedLines: 3, DroppedBytes: 30}, nil,
			"end\n<harness>\n[warn] output truncated: 3 lines (30 bytes) dropped from the start\n</harness>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Result(call, tt.out, tt.err)
			want := model.ToolResultMessage{CallID: "c1", Name: "bash", Text: tt.want, IsError: tt.err != nil}
			if got != want {
				t.Errorf("Result = %+v\nwant %+v", got, want)
			}
		})
	}
}

// run calls t with args in dir and returns its output and error.
func run(t *testing.T, ctx context.Context, tool Tool, dir string, args string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := tool.Run(ctx, Env{Dir: dir}, json.RawMessage(args), &out)
	return out.String(), err
}

func TestRead(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("one\ntwo\nthree"), 0o644)
	os.WriteFile(filepath.Join(dir, "bin"), []byte("a\x00b"), 0o644)
	// One line that fills read's 64 KiB buffer exactly, so it arrives in
	// pieces and the last piece is empty.
	oneLine := strings.Repeat("a", 64<<10)
	os.WriteFile(filepath.Join(dir, "one-line"), []byte(oneLine), 0o644)

	tests := []struct {
		args, want, err string
	}{
		{`{"path": "f.txt", "offset": null, "limit": null}`, "one\ntwo\nthree", ""},
		{`{"path": "f.txt", "offset": 2, "limit": 1}`, "two\n", ""},
		{`{"path": "f.txt", "offset": 3, "limit": null}`, "three", ""},
		{`{"path": "` + filepath.Join(dir, "f.txt") + `", "offset": 1, "limit": 1}`, "one\n", ""},
		{`{"path": "f.txt", "offset": 4, "limit": null}`, "", "f.txt has 3 lines, so there is no line 4"},
		{`{"path": "one-line", "offset": 1, "limit": null}`, oneLine, ""},
		{`{"path": "missing", "offset": null, "limit": null}`, "", "no such file"},
		{`{"path": "bin", "offset": null, "limit": null}`, "", "not a text file"},
		{`{"path": "f.txt", "offset": null, "limit": null, "mode": "x"}`, "", "unknown field"},
	}
	for _, tt := range tests {
		got, err := run(t, t.Context(), Read, dir, tt.args)
		if got != tt.want || (tt.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.err)) {
			t.Errorf("read %s = %q, %v; want %q, error containing %q", tt.args, got, err, tt.want, tt.err)
		}
	}
}

// The file tools refuse a file that is not a regular one, such as a FIFO
// with no peer, rather than block where a cancel cannot reach them.
func TestFileToolsRefuseSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		tool Tool
		args string
	}{
		{Read, `{"path": "pipe", "offset": null, "limit": null}`},
		{Write, `{"path": "pipe", "content": "x"}`},
		{Edit, `{"path": "pipe", "old_text": "x", "new_text": "y"}`},
	} {
		done := make(chan error, 1)
		go func() {
			_, err := run(t, t.Context(), c.tool, dir, c.args)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Errorf("%s of a FIFO: %v, want not a regular file", c.tool.Name, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s of a FIFO blocked", c.tool.Name)
		}
	}
}

func TestBash(t *testing.T) {
	dir := t.TempDir()
	got, err := run(t, t.Context(), Bash, dir, `{"command": "pwd; echo err >&2", "timeout": null}`)
	if err != nil || got != dir+"\nerr\n" {
		t.Errorf("got %q, %v; want the directory and stderr, merged", got, err)
	}

	got, err = run(t, t.Context(), Bash, dir, `{"command": "echo failing; exit 3", "timeout": null}`)
	if err == nil || err.Error() != "exit code 3" || got != "failing\n" {
		t.Errorf("got %q, %v; want the output and exit code 3", got, err)
	}
}

// A timeout and a cancel both kill the command's children, not only bash,
// also when bash has exited and a child it left still holds the output.
func TestBashKillsItsChildren(t *testing.T) {
	for _, tt := range []struct {
		name, command string
		cancel        bool
	}{
		{"timeout", "sleep 30 & echo $! > pid; wait", false},
		{"cancel", "sleep 30 & echo $! > pid; wait", true},
		// bash exits at 0.5 s; the timeout comes while exec waits for the pipe.
		{"timeout after bash exits", "sleep 30 & echo $! > pid; sleep 0.5", false},
		{"cancel after bash exits", "sleep 30 & echo $! > pid", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			pidFile := filepath.Join(dir, "pid")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			args := fmt.Sprintf(`{"command": %q, "timeout": 1}`, tt.command)
			if tt.cancel {
				args = fmt.Sprintf(`{"command": %q, "timeout": null}`, tt.command)
				go func() {
					waitFor(t, func() bool { _, err := os.Stat(pidFile); return err == nil })
					cancel()
				}()
			}

			start := time.Now()
			_, err := run(t, ctx, Bash, dir, args)
			if err == nil || time.Since(start) > 10*time.Second {
				t.Fatalf("returned %v after %s, want an error within seconds", err, time.Since(start))
			}
			data, _ := os.ReadFile(pidFile)
			pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
			waitFor(t, func() bool { return gone(pid) })
		})
	}
}

// A process the command leaves running in the background is killed when the
// command exits, before its timeout, and the result says so.
func TestBashKillsWhatItLeavesRunning(t *testing.T) {
	for _, tt := range []struct{ name, command string }{
		{"holding the output", "sleep 30 & echo $! > pid"},
		{"output redirected", "sleep 30 > /dev/null 2>&1 & echo $! > pid"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			args := fmt.Sprintf(`{"command": %q, "timeout": 30}`, tt.command)
			_, err := run(t, t.Context(), Bash, dir, args)
			if err == nil || !strings.Contains(err.Error(), "killed") {
				t.Errorf("got %v, want an error that says what was killed", err)
			}
			data, _ := os.ReadFile(filepath.Join(dir, "pid"))
			pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
			waitFor(t, func() bool { return gone(pid) })
		})
	}
}

// gone reports whether process pid has ended (a zombie has ended).
func gone(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	return err != nil || strings.Contains(string(stat), ") Z ")
}

func waitFor(t *testing.T, ok func() bool) {
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("condition not met within 5s")
}

func TestWriteAndEdit(t *testing.T) {
	dir := t.TempDir()
	if _, err := run(t, t.Context(), Write, dir, `{"path": "a/b.txt", "content": "hello world\nhello again\n"}`); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "aaa"), []byte("aaa"), 0o644)
	for _, tt := range []struct{ args, err string }{
		{`{"path": "a/b.txt", "old_text": "hello", "new_text": "bye"}`, "occurs more than once"},
		// The two matches overlap: "aa" starts at 0 and at 1.
		{`{"path": "aaa", "old_text": "aa", "new_text": "b"}`, "occurs more than once"},
		{`{"path": "a/b.txt", "old_text": "missing", "new_text": "x"}`, "does not occur"},
		{`{"path": "a/b.txt", "old_text": "hello world", "new_text": "bye world"}`, ""},
	} {
		_, err := run(t, t.Context(), Edit, dir, tt.args)
		if (tt.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.err)) {
			t.Errorf("edit %s: %v, want error containing %q", tt.args, err, tt.err)
		}
	}
	data, _ := os.ReadFile(filepath.Join(dir, "a/b.txt"))
	if string(data) != "bye world\nhello again\n" {
		t.Errorf("file holds %q", data)
	}
}

// A write or edit cancelled before it changes the file, such as while it
// waits for another call on the same file, leaves the file alone.
func TestCancelledWriteAndEditChangeNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	os.WriteFile(path, []byte("old\n"), 0o644)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, c := range []struct {
		tool Tool
		args string
	}{
		{Write, `{"path": "f", "content": "new\n"}`},
		{Write, `{"path": "dir/g", "content": "new\n"}`},
		{Edit, `{"path": "f", "old_text": "old", "new_text": "new"}`},
	} {
		if _, err := run(t, ctx, c.tool, dir, c.args); err == nil {
			t.Errorf("%s %s succeeded after a cancel", c.tool.Name, c.args)
		}
	}
	if data, _ := os.ReadFile(path); string(data) != "old\n" {
		t.Errorf("f holds %q", data)
	}
	if _, err := os.Stat(filepath.Join(dir, "dir")); err == nil {
		t.Error("write created a directory after a cancel")
	}
}

// Parallel edits of one file each land: none reads the file between
// another's read and write, even when some name it by a relative path
// and some by its absolute one.
func TestParallelEditsOfOneFile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir) // with no Env.Dir, a relative path is relative to the process
	os.WriteFile(filepath.Join(dir, "f"), []byte("END\n"), 0o644)
	var wg sync.WaitGroup
	for i := range 50 {
		path := "f"
		if i%2 == 1 {
			path = filepath.Join(dir, "f")
		}
		wg.Go(func() {
			args := fmt.Sprintf(`{"path": %q, "old_text": "END", "new_text": "edit %d\nEND"}`, path, i)
			if _, err := run(t, t.Context(), Edit, "", args); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	data, _ := os.ReadFile(filepath.Join(dir, "f"))
	if n := strings.Count(string(data), "edit "); n != 50 {
		t.Errorf("%d of 50 edits landed", n)
	}
}
