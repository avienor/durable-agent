package durable

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/avienor/iona/internal/model"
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
		askAndHang(dir)
		return
	}
	os.Exit(m.Run())
}

func askAndHang(dir string) {
	h, err := Open(dir, hangingModel{})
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
	h, err := Open(dir, m)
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
	cut := conv.Runs[0].Attempts[0]
	if cut.Answer.Text() != string(shown) || !strings.HasPrefix(cut.Failure, "interrupted") {
		t.Errorf("killed attempt = %+v, want the shown %q, failed as interrupted", cut, shown)
	}
	if answer, ok := conv.Runs[0].Answer(); !ok || answer.Text() != "one two three" {
		t.Errorf("Answer() = %+v, %v; want the resumed answer", answer, ok)
	}
}
