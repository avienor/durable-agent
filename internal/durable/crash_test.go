package durable

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
		if os.Getenv(crashSteerEnv) != "" {
			steerAndHang(dir)
			return
		}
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

// callAndHang asks a question in dir, which is also where tools run, whose
// answer calls the tool name. The call writes "before", and the process
// prints the conversation's ID and then the output once it is committed,
// and hangs in the call until it is killed. A bash call is the built-in
// one: its command also stores its process group in "pid" and adds a line
// to "runs" each time it runs. The built-in read ends too soon to be killed
// in, so a read call is a stand-in that is replay-safe, as read is.
func callAndHang(dir, name string) {
	t := tool.Bash
	args := `{"command": "echo $$ > pid; echo ran >> runs; echo before; sleep 60", "timeout": null}`
	if name == "read" {
		t = tool.Tool{Name: name, Replay: tool.Safe, Run: func(_ context.Context, _ tool.Env, _ json.RawMessage, out io.Writer) error {
			io.WriteString(out, "before\n")
			select {} // never returns: the process is killed in the call
		}}
		args = `{"path": "notes.txt", "offset": null, "limit": null}`
	}
	m := &fakeModel{replies: []fakeReply{{calls: []model.ToolCall{callTo("c1", name, args)}}}}
	h, err := Open(dir, m, Config{Tools: []tool.Tool{t}, Dir: dir})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	printEvents(h, "Go.")
	os.Exit(3) // unreachable: the call never returns
}

// crashSteerEnv, with crashDirEnv, tells the test binary to act as a process
// that crashes after a steer is committed and before it joins: see
// steerAndHang.
const crashSteerEnv = "IONA_TEST_CRASH_STEER"

// steerAndHang asks a question in dir whose answer calls a tool that never
// returns. During the call it sends a steer, prints the conversation's ID
// once the steer is reported as queued, so committed, and hangs until it is
// killed.
func steerAndHang(dir string) {
	hang := tool.Tool{Name: "hang", Replay: tool.Unsafe, Run: func(context.Context, tool.Env, json.RawMessage, io.Writer) error {
		select {} // never returns: the process is killed in the call
	}}
	m := &fakeModel{replies: []fakeReply{{calls: []model.ToolCall{callTo("c1", "hang", "{}")}}}}
	h, err := Open(dir, m, Config{Tools: []tool.Tool{hang}})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	c, err := h.Open(ID{}, "gpt-a")
	if err == nil {
		_, err = c.Send(Input{Text: "Run the tests."})
	}
	for ev := range c.Events() {
		if err != nil {
			break
		}
		switch ev.(type) {
		case CallStarted:
			_, err = c.Send(Input{Text: "Use pnpm."})
		case InputQueued:
			fmt.Println(c.ID())
		}
	}
	fmt.Fprintln(os.Stderr, err)
	os.Exit(2) // the call never returns, unless something failed
}

func askAndHang(dir string) {
	h, err := Open(dir, hangingModel{}, Config{})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	printEvents(h, "Count to three.")
	os.Exit(3) // unreachable: hangingModel never returns
}

// printEvents sends text in a new conversation, prints the conversation's
// ID, and then prints the model's text and the calls' output as they are
// shown, until the process is killed.
func printEvents(h *Harness, text string) {
	c, err := h.Open(ID{}, "gpt-a")
	if err == nil {
		_, err = c.Send(Input{Text: text})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Println(c.ID())
	for ev := range c.Events() {
		switch ev := ev.(type) {
		case Text:
			io.WriteString(os.Stdout, ev.Delta.Text)
		case CallOutput:
			io.WriteString(os.Stdout, ev.Text)
		}
	}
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

	resume(t, h, id)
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
// the output it showed. Another process resumes the run with the built-in
// tools: a read runs again, and a bash call is not run again but reaches
// the model as interrupted, with that output.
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
			if name == "bash" {
				// A killed Iona cannot stop the command, as ADR-0006 says.
				data, _ := os.ReadFile(filepath.Join(dir, "pid"))
				if pgid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
					t.Cleanup(func() { syscall.Kill(-pgid, syscall.SIGKILL) })
				}
			}

			if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("read again\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "ok")}}}}
			h, err := Open(dir, m, Config{Tools: tool.Coding()})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()

			resume(t, h, id)
			res := m.requests[0].Messages[2].(model.ToolResultMessage)
			switch name {
			case "read":
				if res.Text != "read again\n" || res.IsError {
					t.Errorf("result %+v; want the read run again", res)
				}
			case "bash":
				runs, _ := os.ReadFile(filepath.Join(dir, "runs"))
				if string(runs) != "ran\n" || !res.IsError || !strings.HasPrefix(res.Text, "before\n") || !strings.Contains(res.Text, "interrupted") {
					t.Errorf("runs %q, result %+v; want one run and interrupted with the shown output", runs, res)
				}
			}
		})
	}
}

// A process killed after a steer was committed, while it waited for the
// tool round to end, loses nothing: the resumed run reports the steer as
// waiting, and it joins after the cut-off call's result.
func TestSteerSurvivesSIGKILL(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a process")
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), crashDirEnv+"="+dir, crashSteerEnv+"=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read the conversation's ID: %v", err)
	}
	id, err := ParseID(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Kill(); err != nil { // SIGKILL
		t.Fatal(err)
	}
	cmd.Wait()

	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "Using pnpm.")}}}}
	h, err := Open(dir, m, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	call := callTo("c1", "hang", "{}")
	result := tool.Result(call, tool.Output{}, errCallInterrupted)
	checkEvents(t, resume(t, h, id), []Event{
		CallEnded{Result: result},
		InputQueued{Input: InputID{2}, Text: "Use pnpm."},
		InputJoined{InputID{2}},
		AttemptStarted{Turn: 2, Attempt: 1},
		Text{Delta: text(0, "Using pnpm.")},
		RunAnswered{},
	})
	checkHistory(t, m, 0, []model.HistoryMessage{
		model.UserText("Run the tests."),
		model.Message{Role: model.RoleAssistant, Model: "gpt-a", StopReason: model.Stop, Content: []model.Part{call}},
		result,
		model.UserText("Use pnpm."),
	})
}
