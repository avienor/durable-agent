package durable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avienor/iona/internal/model"
	"github.com/avienor/iona/internal/tool"
)

func fakeTool(name string, replay tool.Replay, run func(ctx context.Context, args string, out io.Writer) error) tool.Tool {
	return tool.Tool{
		Name:       name,
		Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`),
		Replay:     replay,
		Run: func(ctx context.Context, _ tool.Env, args json.RawMessage, out io.Writer) error {
			return run(ctx, string(args), out)
		},
	}
}

var echo = fakeTool("echo", tool.Safe, func(_ context.Context, args string, out io.Writer) error {
	_, err := io.WriteString(out, args)
	return err
})

func callTo(id, name, args string) model.ToolCall {
	return model.ToolCall{ID: id, Name: name, Arguments: args, Opaque: `{"v":1,"id":"fc_` + id + `"}`}
}

func openWith(t *testing.T, m Model, cfg Config) *Harness {
	t.Helper()
	h, err := Open(t.TempDir(), m, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

// A run goes on while the model calls tools: each call's result goes back
// with the next request, after the message that asked for it.
func TestRunWithTools(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{deltas: []model.TextDelta{text(0, "Looking.")}, calls: []model.ToolCall{callTo("c1", "echo", "hi"), callTo("c2", "echo", "there")}},
		{deltas: []model.TextDelta{text(0, "Done.")}},
	}}
	h := openWith(t, m, Config{Tools: []tool.Tool{echo}})

	id, evs := ask(t, h, ID{}, "gpt-a", "Say hi there.")
	var shown []string
	for _, ev := range evs {
		switch ev := ev.(type) {
		case CallStarted:
			shown = append(shown, fmt.Sprintf("call %s %d", ev.Call.ID, ev.Execution))
		case CallOutput:
			shown = append(shown, "output "+ev.CallID+" "+ev.Text)
		case CallEnded:
			shown = append(shown, "result "+ev.Result.CallID)
		}
	}

	want := []model.HistoryMessage{
		model.UserText("Say hi there."),
		model.Message{Role: model.RoleAssistant, Model: "gpt-a", StopReason: model.Stop, Content: []model.Part{
			model.Text{Text: "Looking."}, callTo("c1", "echo", "hi"), callTo("c2", "echo", "there"),
		}},
		model.ToolResultMessage{CallID: "c1", Name: "echo", Text: "hi"},
		model.ToolResultMessage{CallID: "c2", Name: "echo", Text: "there"},
	}
	if len(m.requests) != 2 || !reflect.DeepEqual(withoutSent(m.requests[1].Messages), want) {
		t.Fatalf("second request's history = %+v\nwant %+v", m.requests[len(m.requests)-1].Messages, want)
	}
	if specs := m.requests[0].Tools; len(specs) != 1 || specs[0].Name != "echo" {
		t.Errorf("the model was offered %+v, want echo", specs)
	}
	for _, c := range []string{"c1", "c2"} {
		call := slices.Index(shown, "call "+c+" 1")
		output := slices.IndexFunc(shown, func(s string) bool { return strings.HasPrefix(s, "output "+c) })
		result := slices.Index(shown, "result "+c)
		if call < 0 || output < call || result < output {
			t.Errorf("shown %q: want call, output and result of %s in that order", shown, c)
		}
	}

	conv, err := h.Read(id, Window{})
	if err != nil {
		t.Fatal(err)
	}
	run := conv.Runs[0]
	if len(run.Turns) != 2 || len(run.Turns[0].Calls) != 2 || run.Turns[0].Calls[1].Result.Text != "there" {
		t.Errorf("Read = %+v, want two turns, the first with both calls and their results", run)
	}
	if answer, ok := run.Answer(); !ok || answer.Text() != "Done." {
		t.Errorf("Answer() = %q, %v; want %q", answer.Text(), ok, "Done.")
	}
}

// Instructions go with every request of a run, and come from the harness
// that sends: a conversation does not keep the text it started with.
func TestEveryRequestCarriesInstructions(t *testing.T) {
	dir := t.TempDir()
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{callTo("c1", "echo", "hi")}},
		{deltas: []model.TextDelta{text(0, "Done.")}},
		{deltas: []model.TextDelta{text(0, "Hi again.")}},
	}}
	h, err := Open(dir, m, Config{Tools: []tool.Tool{echo}, Instructions: "Be warm."})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := ask(t, h, ID{}, "gpt-a", "Hello.")
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if h, err = Open(dir, m, Config{Instructions: "Be brief."}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	ask(t, h, id, "", "Again.")

	var got []string
	for _, req := range m.requests {
		got = append(got, req.Instructions)
	}
	if want := []string{"Be warm.", "Be warm.", "Be brief."}; !slices.Equal(got, want) {
		t.Errorf("instructions sent = %q, want %q", got, want)
	}
}

// A call's output is shown in full, as a terminal would show it, while the
// model reads and the store keeps only its bounded end.
func TestOutputShownInFullStoredBounded(t *testing.T) {
	printed := strings.Repeat("first\n", 10_000) + strings.Repeat("last\n", 10_000)
	loud := fakeTool("loud", tool.Unsafe, func(_ context.Context, _ string, out io.Writer) error {
		_, err := io.WriteString(out, printed)
		return err
	})
	loud.Keep = tool.Tail
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{callTo("c1", "loud", "{}")}},
		{deltas: []model.TextDelta{text(0, "Done.")}},
	}}
	h := openWith(t, m, Config{Tools: []tool.Tool{loud}})

	_, evs := ask(t, h, ID{}, "gpt-a", "Be loud.")
	var shown strings.Builder
	for _, ev := range evs {
		if o, ok := ev.(CallOutput); ok {
			shown.WriteString(o.Text)
		}
	}
	if shown.String() != printed {
		t.Errorf("shown %d bytes, want all %d printed", shown.Len(), len(printed))
	}
	res := m.requests[1].Messages[2].(model.ToolResultMessage)
	if strings.Contains(res.Text, "first") || !strings.Contains(res.Text, "output truncated") {
		t.Errorf("the model read %d bytes starting %q, want only the bounded end and a note", len(res.Text), res.Text[:20])
	}
}

// Calls of one turn run at once, and their results reach the model in the
// order of the calls, whatever order they finish in.
func TestParallelCallsKeepCallOrder(t *testing.T) {
	secondDone := make(chan struct{})
	slow := fakeTool("slow", tool.Unsafe, func(ctx context.Context, _ string, out io.Writer) error {
		select {
		case <-secondDone: // only possible if the calls run at once
		case <-time.After(5 * time.Second):
			return errors.New("the other call never ran alongside this one")
		}
		_, err := io.WriteString(out, "first")
		return err
	})
	fast := fakeTool("fast", tool.Unsafe, func(ctx context.Context, _ string, out io.Writer) error {
		defer close(secondDone)
		_, err := io.WriteString(out, "second")
		return err
	})
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{callTo("c1", "slow", "{}"), callTo("c2", "fast", "{}")}},
		{deltas: []model.TextDelta{text(0, "ok")}},
	}}
	h := openWith(t, m, Config{Tools: []tool.Tool{slow, fast}})

	_, evs := ask(t, h, ID{}, "gpt-a", "Go.")
	var finished []string
	for _, ev := range evs {
		if e, ok := ev.(CallEnded); ok {
			finished = append(finished, e.Result.CallID)
		}
	}
	if !slices.Equal(finished, []string{"c2", "c1"}) {
		t.Errorf("results shown in order %v, want c2 to finish first", finished)
	}
	history := m.requests[1].Messages
	first, second := history[2].(model.ToolResultMessage), history[3].(model.ToolResultMessage)
	if first.CallID != "c1" || first.Text != "first" || second.CallID != "c2" || second.Text != "second" {
		t.Errorf("results sent as %+v, %+v; want c1 then c2", first, second)
	}
}

// A call to a tool the harness does not have gets an error result, and the
// run goes on.
func TestCallToUnknownTool(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{callTo("c1", "nope", "{}")}},
		{deltas: []model.TextDelta{text(0, "Sorry.")}},
	}}
	h := openWith(t, m, Config{Tools: []tool.Tool{echo}})
	ask(t, h, ID{}, "gpt-a", "Go.")
	res := m.requests[1].Messages[2].(model.ToolResultMessage)
	if !res.IsError || !strings.Contains(res.Text, `no tool is named "nope"`) {
		t.Errorf("result = %+v, want an error naming the tool", res)
	}
}

// A run that reaches its turn limit ends with an error that names it.
func TestTurnLimit(t *testing.T) {
	again := fakeReply{calls: []model.ToolCall{callTo("c", "echo", "{}")}}
	m := &fakeModel{replies: []fakeReply{again, again, again}}
	h := openWith(t, m, Config{Tools: []tool.Tool{echo}, MaxTurns: 2})

	id, evs := ask(t, h, ID{}, "gpt-a", "Loop.")
	if want := (RunFailed{Failure: "stopped after 2 turns, the run's limit"}); end(evs) != want {
		t.Fatalf("run ended with %+v, want %+v", end(evs), want)
	}
	if len(m.requests) != 2 {
		t.Errorf("sent %d requests, want 2", len(m.requests))
	}
	conv, _ := h.Read(id, Window{})
	if run := conv.Runs[0]; run.StopReason != model.StopError || !strings.Contains(run.Failure, "2 turns") {
		t.Errorf("run ended %q with failure %q, want error and the limit", run.StopReason, run.Failure)
	}
}

// Abort during a call stops it. It gets an aborted result holding the output
// committed before, a call that had already finished keeps its result, and
// the run ends as aborted. The conversation stays open: the next input
// starts a run that sends both results as history.
func TestAbortDuringCall(t *testing.T) {
	var h *Harness
	stopped, marked := false, false
	pressed := make(chan struct{}) // closed at the abort
	checked := make(chan struct{}) // closed once the stopped call looked for the mark
	hang := fakeTool("hang", tool.Unsafe, func(ctx context.Context, _ string, out io.Writer) error {
		io.WriteString(out, "partial\n")
		<-ctx.Done()
		stopped = true
		// The abort mark is committed before the call is stopped.
		h.db.QueryRow(`SELECT count(*) = 1 FROM run_control WHERE abort_requested_ms IS NOT NULL`).Scan(&marked)
		close(checked)
		return ctx.Err()
	})
	m := &fakeModel{replies: []fakeReply{
		{calls: []model.ToolCall{callTo("c1", "echo", "done"), callTo("c2", "hang", "{}")}},
		{deltas: []model.TextDelta{text(0, "ok")}},
	}}
	h = openWith(t, m, Config{Tools: []tool.Tool{echo, hang}})
	// The first commit after the abort, the abort mark's, waits a moment for
	// the call to look. If the call were stopped first, it would look before
	// the mark is committed, and see none.
	var wait sync.Once
	now := h.now
	h.now = func() time.Time {
		select {
		case <-pressed:
			wait.Do(func() {
				select {
				case <-checked:
				case <-time.After(200 * time.Millisecond):
				}
			})
		default:
		}
		return now()
	}

	c, err := h.Open(ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	if _, err := c.Send(Input{Text: "Go."}); err != nil {
		t.Fatal(err)
	}
	var press sync.Once
	var shown []model.ToolResultMessage
	evs := takeRun(t, c, func(ev Event) {
		switch ev := ev.(type) {
		case CallOutput:
			if ev.CallID == "c2" {
				// The output is committed: now abort.
				press.Do(func() {
					close(pressed)
					if err := c.Abort(); err != nil {
						t.Errorf("Abort: %v", err)
					}
				})
			}
		case CallEnded:
			shown = append(shown, ev.Result)
		}
	})
	if end(evs) != (RunAborted{}) {
		t.Fatalf("run ended with %+v, want it aborted", end(evs))
	}
	if !stopped || !marked {
		t.Errorf("hanging call stopped: %v, abort mark committed before: %v; want both", stopped, marked)
	}
	if i := slices.IndexFunc(shown, func(r model.ToolResultMessage) bool { return r.CallID == "c2" }); i < 0 || !strings.Contains(shown[i].Text, "aborted") {
		t.Errorf("results shown: %+v; want the stopped call's aborted result among them", shown)
	}

	if _, err := c.Send(Input{Text: "Again."}); err != nil {
		t.Fatalf("Send after the abort: %v", err)
	}
	if evs := takeRun(t, c, nil); end(evs) != (RunAnswered{}) {
		t.Fatalf("run after the abort ended with %+v", end(evs))
	}
	history := m.requests[1].Messages
	done, aborted := history[2].(model.ToolResultMessage), history[3].(model.ToolResultMessage)
	if done.Text != "done" || done.IsError {
		t.Errorf("finished call's result = %+v, want it kept", done)
	}
	if !aborted.IsError || !strings.Contains(aborted.Text, "partial") || !strings.Contains(aborted.Text, "aborted") {
		t.Errorf("stopped call's result = %+v, want aborted with its output", aborted)
	}
}

// An abort after a call's intent is committed but before it starts, here
// while the call waits to be shown, keeps it from starting: it gets an
// aborted result.
func TestAbortBeforeCallStarts(t *testing.T) {
	ran := false
	write := fakeTool("write", tool.Unsafe, func(context.Context, string, io.Writer) error { ran = true; return nil })
	m := &fakeModel{replies: []fakeReply{{calls: []model.ToolCall{callTo("c1", "write", "{}")}}}}
	h := openWith(t, m, Config{Tools: []tool.Tool{write}})
	c, err := h.Open(ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	if _, err := c.Send(Input{Text: "Go."}); err != nil {
		t.Fatal(err)
	}
	for ev := range c.Events() {
		if _, ok := ev.(AttemptStarted); ok {
			break
		}
	}
	// The run commits the call's intent, then waits for CallStarted to be
	// taken, which it is only after the abort.
	deadline := time.Now().Add(5 * time.Second)
	for intents := 0; intents == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the call's intent was never committed")
		}
		h.db.QueryRow(`SELECT count(*) FROM tool_runs`).Scan(&intents)
	}
	if err := c.Abort(); err != nil {
		t.Fatal(err)
	}
	if evs := takeRun(t, c, nil); end(evs) != (RunAborted{}) {
		t.Fatalf("run ended with %+v, want it aborted", end(evs))
	}
	if ran {
		t.Error("the call ran after the abort")
	}
	conv, _ := h.Read(c.ID(), Window{})
	if res := conv.Runs[0].Turns[0].Calls[0].Result; res == nil || !strings.Contains(res.Text, "aborted") {
		t.Errorf("result = %+v, want aborted", res)
	}
}

// Abort with no run going on does nothing, and the conversation takes the
// next input.
func TestAbortWithNoRun(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "Paris")}}}}
	h := open(t, m)
	c, err := h.Open(ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	if err := c.Abort(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(Input{Text: "Capital of France?"}); err != nil {
		t.Fatal(err)
	}
	if evs := takeRun(t, c, nil); end(evs) != (RunAnswered{}) {
		t.Errorf("run ended with %+v, want it answered", end(evs))
	}
}

// A resume that let a cut-off call run again, and then crashed before the
// call started, leaves the call for the next resume to decide on again. By
// then the tool may no longer be replay-safe.
func TestResumeDecidesAgainOnACallAnEarlierResumeLeft(t *testing.T) {
	dir := t.TempDir()
	safe := fakeTool("t", tool.Safe, func(context.Context, string, io.Writer) error { return nil })
	h, err := Open(dir, &fakeModel{}, Config{Tools: []tool.Tool{safe}})
	if err != nil {
		t.Fatal(err)
	}
	id, r := cutOff(t, h, "t", tool.Safe, 1)
	if _, err := h.recover(r, quiet()); err != nil { // lets the call run again; then the crash
		t.Fatal(err)
	}
	h.Close()

	ran := false
	unsafe := fakeTool("t", tool.Unsafe, func(context.Context, string, io.Writer) error { ran = true; return nil })
	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "ok")}}}}
	h, err = Open(dir, m, Config{Tools: []tool.Tool{unsafe}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	resume(t, h, id)
	res := m.requests[0].Messages[2].(model.ToolResultMessage)
	if ran || !strings.Contains(res.Text, "interrupted") {
		t.Errorf("ran = %v, result = %+v; want no run and interrupted", ran, res)
	}
}

// cutOff stores what a crash during a call to name leaves: the turn that
// asked for it, and the call's intent with output, but no result. The tool
// was declared stored when the call started. It returns the conversation and
// its run.
func cutOff(t *testing.T, h *Harness, name string, stored tool.Replay, runs int) (ID, run) {
	t.Helper()
	id := newID()
	r, _, err := h.accept(id, Input{Text: "Go."}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	msg := model.Message{Role: model.RoleAssistant, Model: "gpt-a", StopReason: model.Stop, Content: []model.Part{callTo("c1", name, "{}")}}
	if _, _, err := h.endAttempt(r, 1, msg, nil, time.Time{}, "gpt-a"); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= runs; n++ {
		if n > 1 {
			if _, err := h.recover(r, quiet()); err != nil { // the crash before this run
				t.Fatal(err)
			}
		}
		j := &job{callState: callState{part: 0}, tool: tool.Tool{Name: name, Replay: stored}, number: n, buf: tool.NewBuffer(tool.Head)}
		j.buf.Write([]byte("before\n"))
		j.dirty = true
		if err := h.startToolRuns(r, 1, []*job{j}); err != nil {
			t.Fatal(err)
		}
		if err := h.storeOutputs(r, 1, []*job{j}); err != nil {
			t.Fatal(err)
		}
	}
	return id, r
}

// After a crash, a call runs again only when its tool was replay-safe when
// it started and still is. Otherwise the model is told it was interrupted,
// with the output stored before the crash.
func TestResumeCutOffCall(t *testing.T) {
	tests := []struct {
		name            string
		stored, current tool.Replay
		runs            bool
	}{
		{"safe then and now", tool.Safe, tool.Safe, true},
		{"unsafe", tool.Unsafe, tool.Unsafe, false},
		{"safe then, unsafe now", tool.Safe, tool.Unsafe, false},
		{"unsafe then, safe now", tool.Unsafe, tool.Safe, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ran := false
			current := fakeTool("t", tt.current, func(_ context.Context, _ string, out io.Writer) error {
				ran = true
				_, err := io.WriteString(out, "again\n")
				return err
			})
			m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "ok")}}}}
			h := openWith(t, m, Config{Tools: []tool.Tool{current}})
			id, _ := cutOff(t, h, "t", tt.stored, 1)

			evs := resume(t, h, id)
			res := m.requests[0].Messages[2].(model.ToolResultMessage)
			if ran != tt.runs {
				t.Errorf("ran again = %v, want %v", ran, tt.runs)
			}
			if tt.runs && (res.Text != "again\n" || res.IsError || evs[0] != Event(CallStarted{Call: callTo("c1", "t", "{}"), Execution: 2})) {
				t.Errorf("result = %+v after events %+v, want the second execution's output", res, evs)
			}
			if !tt.runs && (!res.IsError || !strings.Contains(res.Text, "before") || !strings.Contains(res.Text, "interrupted")) {
				t.Errorf("result = %+v, want interrupted with the output from before the crash", res)
			}
			if !tt.runs && evs[0] != Event(CallEnded{Result: res}) {
				t.Errorf("events = %+v; want them to start with the interrupted result", evs)
			}
		})
	}
}

// A replay-safe call that crashed the process 5 times is not run again.
func TestResumeGivesUpOnACallThatKeepsCrashing(t *testing.T) {
	ran := false
	safe := fakeTool("t", tool.Safe, func(context.Context, string, io.Writer) error { ran = true; return nil })
	m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "ok")}}}}
	h := openWith(t, m, Config{Tools: []tool.Tool{safe}})
	id, _ := cutOff(t, h, "t", tool.Safe, maxAttempts)

	resume(t, h, id)
	res := m.requests[0].Messages[2].(model.ToolResultMessage)
	if ran || !res.IsError || !strings.Contains(res.Text, "5 times") {
		t.Errorf("ran = %v, result = %+v; want no run and an error naming the 5 crashes", ran, res)
	}
}

// A crash after an abort committed its mark, but before the run ended, is
// not taken for a crash in the tool: resume ends the run as aborted and asks
// the model nothing.
func TestResumeFinishesAnAbortCutOffByACrash(t *testing.T) {
	m := &fakeModel{}
	h := openWith(t, m, Config{Tools: []tool.Tool{echo}})
	id, r := cutOff(t, h, "echo", tool.Safe, 1)
	if err := h.requestAbort(r); err != nil {
		t.Fatal(err)
	}

	if evs := resume(t, h, id); end(evs) != (RunAborted{}) {
		t.Fatalf("resume ended with %+v, want the abort finished", end(evs))
	}
	if len(m.requests) != 0 {
		t.Errorf("the model was asked %d times, want none", len(m.requests))
	}
	conv, _ := h.Read(id, Window{})
	run := conv.Runs[0]
	if run.StopReason != model.StopAborted || !strings.Contains(run.Turns[0].Calls[0].Result.Text, "aborted") {
		t.Errorf("run = %+v, want it aborted with an aborted result", run)
	}
}

// Abort stops a running call even while the frontend takes no events and
// the run waits to give it the call's output.
func TestAbortWhileFrontendLags(t *testing.T) {
	stopped := make(chan struct{})
	ready := fakeTool("ready", tool.Unsafe, func(ctx context.Context, _ string, out io.Writer) error {
		io.WriteString(out, "ready\n")
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	})
	m := &fakeModel{replies: []fakeReply{{calls: []model.ToolCall{callTo("c1", "ready", "{}")}}}}
	h := openWith(t, m, Config{Tools: []tool.Tool{ready}})
	c, err := h.Open(ID{}, "gpt-a")
	if err != nil {
		t.Fatal(err)
	}
	defer closeConv(t, c)
	if _, err := c.Send(Input{Text: "Go."}); err != nil {
		t.Fatal(err)
	}
	for ev := range c.Events() {
		if _, ok := ev.(CallStarted); ok {
			break
		}
	}
	// Once the output is committed, the run waits to give it to the frontend.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var out string
		h.db.QueryRow(`SELECT output FROM tool_runs`).Scan(&out)
		if out == "ready\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the call's output was not committed")
		}
	}
	if err := c.Abort(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("the call ran on after Abort")
	}
	evs := takeRun(t, c, nil)
	if end(evs) != (RunAborted{}) {
		t.Errorf("run ended with %+v, want it aborted", end(evs))
	}
	i := slices.IndexFunc(evs, func(ev Event) bool { _, ok := ev.(CallEnded); return ok })
	if i < 0 || !strings.Contains(evs[i].(CallEnded).Result.Text, errCallAborted.Error()) {
		t.Errorf("events %+v; want the call's result aborted", evs)
	}
}
