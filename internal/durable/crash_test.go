package durable

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/avienor/iona/internal/model"
	"github.com/avienor/iona/internal/tool"
)

// crashDirEnv tells the test binary to act as a process that crashes: see
// TestMain.
const crashDirEnv = "IONA_TEST_CRASH_DIR"

// shownBeforeCrash is the text the crashing process shows, in three deltas.
var shownBeforeCrash = []string{"one ", "two ", "three "}

// TestMain runs the tests, unless crashDirEnv is set: then the binary asks a
// question in that directory, prints the conversation's ID and the answer's
// deltas, and hangs until it is killed.
func TestMain(m *testing.M) {
	if dir := os.Getenv(crashDirEnv); dir != "" {
		if name := os.Getenv(crashToolEnv); name != "" {
			callAndHang(dir, name)
			return
		}
		askAndHang(dir)
		return
	}
	os.Exit(m.Run())
}

// crashToolEnv, with crashDirEnv, tells the test binary to act as a process
// that crashes in a tool call: see callAndHang.
const crashToolEnv = "IONA_TEST_CRASH_TOOL"

// callAndHang asks a question in dir whose answer calls the tool name,
// declared replay-safe if it is "read". The tool writes "before", and the
// process prints the conversation's ID and then the output once it is
// committed, and hangs in the call until it is killed.
func callAndHang(dir, name string) {
	replay := tool.Unsafe
	if name == "read" {
		replay = tool.Safe
	}
	hang := tool.Tool{Name: name, Replay: replay, Run: func(_ context.Context, _ tool.Env, _ json.RawMessage, out io.Writer) error {
		io.WriteString(out, "before\n")
		select {} // never returns: the process is killed in the call
	}}
	m := &fakeModel{replies: []fakeReply{{calls: []model.ToolCall{callTo("c1", name, "{}")}}}}
	h, err := Open(dir, m, Config{Tools: []tool.Tool{hang}})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	h.Ask(context.Background(), Question{Text: "Go.", Model: "gpt-a"}, Output{
		Begin: func(id ID, _ int) error {
			_, err := fmt.Println(id)
			return err
		},
		Output: func(_, text string) error {
			_, err := io.WriteString(os.Stdout, text)
			return err
		},
	})
	os.Exit(3) // unreachable: the call never returns
}

func askAndHang(dir string) {
	h, err := Open(dir, hangingModel{}, Config{})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	h.Ask(context.Background(), Question{Text: "Count to three.", Model: "gpt-a"}, Output{
		Begin: func(id ID, _ int) error {
			_, err := fmt.Println(id)
			return err
		},
		Text: func(d model.TextDelta) error {
			_, err := io.WriteString(os.Stdout, d.Text)
			return err
		},
	})
	os.Exit(3) // unreachable: hangingModel never returns
}

// hangingModel shows shownBeforeCrash and then waits to be killed.
type hangingModel struct{}

func (hangingModel) Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error) {
	for _, s := range shownBeforeCrash {
		if err := onText(model.TextDelta{Text: s}); err != nil {
			return model.Message{}, err
		}
	}
	time.Sleep(time.Hour)
	return model.Message{}, nil
}

// A process killed with SIGKILL mid-answer leaves every character it showed
// stored, and its lock free: another process resumes the run.
func TestResumeAfterSIGKILL(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a process")
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), crashDirEnv+"="+dir)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

	r := bufio.NewReader(stdout)
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read the conversation's ID: %v", err)
	}
	id, err := ParseID(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join(shownBeforeCrash, "")
	shown := make([]byte, len(want))
	if _, err := io.ReadFull(r, shown); err != nil {
		t.Fatalf("read the shown text: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil { // SIGKILL
		t.Fatal(err)
	}
	cmd.Wait()

	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "one two three")}}}}
	h, err := Open(dir, m, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	useClock(h)

	found, err := h.Resume(t.Context(), id, Output{})
	if !found || err != nil {
		t.Fatalf("Resume = %v, %v; want true, nil", found, err)
	}
	conv, err := h.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	cut := conv.Runs[0].Turns[0].Attempts[0]
	if cut.Answer.Text() != string(shown) || !strings.HasPrefix(cut.Failure, "interrupted") {
		t.Errorf("killed attempt = %+v, want the shown %q, failed as interrupted", cut, shown)
	}
	if answer, ok := conv.Runs[0].Answer(); !ok || answer.Text() != "one two three" {
		t.Errorf("Answer() = %+v, %v; want the resumed answer", answer, ok)
	}
}

// A process killed with SIGKILL in a tool call leaves the call's intent and
// the output it showed. Another process resumes the run: a replay-safe read
// runs again, and an unsafe bash call reaches the model as interrupted, with
// that output.
func TestResumeAfterSIGKILLInACall(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a process")
	}
	for _, name := range []string{"bash", "read"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = append(os.Environ(), crashDirEnv+"="+dir, crashToolEnv+"="+name)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

			r := bufio.NewReader(stdout)
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatalf("read the conversation's ID: %v", err)
			}
			id, err := ParseID(strings.TrimSpace(line))
			if err != nil {
				t.Fatal(err)
			}
			if shown, err := r.ReadString('\n'); err != nil || shown != "before\n" {
				t.Fatalf("read the shown output: %q, %v", shown, err)
			}
			if err := cmd.Process.Kill(); err != nil { // SIGKILL
				t.Fatal(err)
			}
			cmd.Wait()

			ran := false
			again := fakeTool(name, tool.Unsafe, func(_ context.Context, _ string, out io.Writer) error {
				ran = true
				_, err := io.WriteString(out, "read again\n")
				return err
			})
			if name == "read" {
				again.Replay = tool.Safe
			}
			m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "ok")}}}}
			h, err := Open(dir, m, Config{Tools: []tool.Tool{again}})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()

			if found, err := h.Resume(t.Context(), id, Output{}); !found || err != nil {
				t.Fatalf("Resume = %v, %v; want true, nil", found, err)
			}
			res := m.requests[0].Messages[2].(model.ToolResultMessage)
			switch name {
			case "read":
				if !ran || res.Text != "read again\n" || res.IsError {
					t.Errorf("ran again: %v, result %+v; want the read run again", ran, res)
				}
			case "bash":
				if ran || !res.IsError || !strings.HasPrefix(res.Text, "before\n") || !strings.Contains(res.Text, "interrupted") {
					t.Errorf("ran again: %v, result %+v; want no run and interrupted with the shown output", ran, res)
				}
			}
		})
	}
}
