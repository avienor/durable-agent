package main

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/avienor/durable-agent/chatgpt"
	"github.com/avienor/durable-agent/durable"
	"github.com/avienor/durable-agent/internal/auth"
	"github.com/avienor/durable-agent/internal/home"
	"github.com/avienor/durable-agent/model"
	"github.com/avienor/durable-agent/tool"
)

const usage = "usage: durable-agent login | durable-agent logout | durable-agent models | durable-agent chat [-model slug] [-effort level] [-c id] | durable-agent ask [-model slug] [-effort level] [-c id] question | durable-agent show id | durable-agent resume id"

const effortHelp = "the reasoning effort, one the model lists. Default: the conversation's last while the model stays the same, or the model's own"

const defaultModel = "gpt-6.1-sol"

//go:embed instructions.md
var instructions string

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "durable-agent:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "login", "logout", "models":
		if len(rest) != 0 {
			return errors.New(usage)
		}
	case "show", "resume":
		if len(rest) != 1 {
			return errors.New(usage)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	switch cmd {
	case "login":
		return login(ctx)
	case "logout":
		return logout(ctx)
	case "models":
		return models(ctx)
	case "chat":
		return chat(ctx, rest)
	case "ask":
		return ask(ctx, rest)
	case "show":
		return show(rest[0])
	case "resume":
		return resume(ctx, rest[0])
	default:
		return fmt.Errorf("unknown command %q\n%s", cmd, usage)
	}
}

func login(ctx context.Context) error {
	dir, err := home.Dir()
	if err != nil {
		return err
	}
	err = auth.NewStore(dir).Login(ctx, auth.LoginOptions{
		AgentName: "durable-agent",
		OpenURL:   openBrowser,
	})
	if err != nil {
		return err
	}
	fmt.Println("Signed in. Tokens saved to", filepath.Join(dir, "auth.json"))
	return nil
}

func logout(ctx context.Context) error {
	dir, err := home.Dir()
	if err != nil {
		return err
	}
	err = auth.NewStore(dir).Logout(ctx)
	if errors.Is(err, auth.ErrSignedOut) {
		fmt.Println("Already signed out.")
		return nil
	}
	if err != nil {
		return err
	}
	fmt.Println("Signed out.")
	return nil
}

func models(ctx context.Context) error {
	c, err := client()
	if err != nil {
		return err
	}
	slugs, err := c.Models(ctx)
	if err != nil {
		return err
	}
	for _, s := range slugs {
		fmt.Println(s)
	}
	return nil
}

func ask(ctx context.Context, args []string) (err error) {
	flags := flag.NewFlagSet("ask", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // the error returned below says it once
	slug := flags.String("model", "", "the model to ask; durable-agent models lists them. Default: the conversation's last, or "+defaultModel)
	effort := flags.String("effort", "", effortHelp)
	conv := flags.String("c", "", "the conversation to continue")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	question := strings.Join(flags.Args(), " ")
	if question == "" {
		return errors.New(usage)
	}
	id, slugFor, err := target(*conv, *slug)
	if err != nil {
		return err
	}

	h, err := harness()
	if err != nil {
		return err
	}
	defer h.Close()
	c, err := h.Open(ctx, id, slugFor, model.Effort(*effort))
	if err != nil {
		return err
	}
	defer closeConv(c, &err)

	fmt.Fprintln(os.Stderr, "conversation", c.ID())
	return askIn(ctx, h, c, question)
}

func askIn(ctx context.Context, h *durable.Harness, c *durable.Conv, question string) error {
	var p printer
	if c.Resumed() {
		if err := finish(ctx, h, c, &p); err != nil {
			return fmt.Errorf("question not sent: %w", err)
		}
	}
	if _, err := c.Send(durable.Input{Text: question}); err != nil {
		return err
	}
	return follow(ctx, c, &p)
}

func chat(ctx context.Context, args []string) (err error) {
	flags := flag.NewFlagSet("chat", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	slug := flags.String("model", "", "the model to ask; durable-agent models lists them. Default: the conversation's last, or "+defaultModel)
	effort := flags.String("effort", "", effortHelp)
	conv := flags.String("c", "", "the conversation to continue")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if flags.NArg() != 0 {
		return errors.New(usage)
	}
	id, slugFor, err := target(*conv, *slug)
	if err != nil {
		return err
	}

	h, err := harness()
	if err != nil {
		return err
	}
	defer h.Close()
	c, err := h.Open(ctx, id, slugFor, model.Effort(*effort))
	if err != nil {
		return err
	}
	defer closeConv(c, &err)

	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)

	fmt.Fprintf(os.Stderr, "conversation %s: each line is sent, and /compact [focus] summarizes older turns. Ctrl-C stops a run, Ctrl-D leaves.\n", c.ID())
	if c.Resumed() {
		fmt.Fprintln(os.Stderr, "going on with the run that was cut off")
	}
	printed := make(chan error, 1)
	go func() { printed <- printRuns(c) }()
	lines, ended := readLines(os.Stdin)
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				if err := leave(h, c, printed); err != nil {
					return err
				}
				if err := <-ended; err != nil {
					return fmt.Errorf("read input: %w", err)
				}
				return nil
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			in := durable.Input{Text: line}
			if focus, ok := strings.CutPrefix(line, "/compact"); ok && (focus == "" || focus[0] == ' ') {
				in = durable.Input{Compact: true, Text: strings.TrimSpace(focus)}
			}
			if _, err := c.Send(in); err != nil {
				if !in.Compact {
					return err
				}
				fmt.Fprintln(os.Stderr, "durable-agent:", err)
			}
		case <-interrupts:
			if err := c.Abort(); err != nil {
				return err
			}
		case err := <-printed:
			return err
		}
	}
}

func printRuns(c *durable.Conv) error {
	var p printer
	for ev := range c.Events() {
		if err := p.print(ev); err != nil {
			return err
		}
		if err := runErr(ev); err != nil {
			if err := p.line("durable-agent: " + err.Error()); err != nil {
				return err
			}
		}
	}
	return nil
}

func leave(h *durable.Harness, c *durable.Conv, printed <-chan error) error {
	if err := c.Close(); err != nil {
		return err
	}
	if err := <-printed; err != nil {
		return err
	}
	open, err := runGoesOn(h, c.ID())
	if err != nil {
		return err
	}
	if open {
		fmt.Fprintf(os.Stderr, "the run is unfinished; durable-agent chat -c %s goes on with it\n", c.ID())
	}
	return nil
}

func runGoesOn(h *durable.Harness, id durable.ID) (bool, error) {
	conv, err := h.Read(id, durable.Window{Last: 1})
	if errors.Is(err, durable.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return conv.Runs[len(conv.Runs)-1].StopReason == "", nil
}

func readLines(r io.Reader) (lines <-chan string, ended <-chan error) {
	out, end := make(chan string), make(chan error, 1)
	go func() {
		defer close(out)
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadString('\n')
			if line = strings.TrimSuffix(line, "\n"); line != "" {
				out <- line
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					err = nil
				}
				end <- err
				return
			}
		}
	}()
	return out, end
}

func target(conv, slug string) (durable.ID, string, error) {
	if conv == "" {
		if slug == "" {
			slug = defaultModel
		}
		return durable.ID{}, slug, nil
	}
	id, err := durable.ParseID(conv)
	return id, slug, err
}

func resume(ctx context.Context, arg string) (err error) {
	id, err := durable.ParseID(arg)
	if err != nil {
		return err
	}
	h, err := harness()
	if err != nil {
		return err
	}
	defer h.Close()
	c, err := h.Open(ctx, id, "", "")
	if err != nil {
		return err
	}
	defer closeConv(c, &err)

	if !c.Resumed() {
		fmt.Println("nothing to resume")
		return nil
	}
	fmt.Fprintln(os.Stderr, "conversation", id)
	var p printer
	return finish(ctx, h, c, &p)
}

func finish(ctx context.Context, h *durable.Harness, c *durable.Conv, p *printer) error {
	for {
		if err := follow(ctx, c, p); err != nil {
			return err
		}
		open, err := runGoesOn(h, c.ID())
		if err != nil || !open {
			return err
		}
	}
}

func follow(ctx context.Context, c *durable.Conv, p *printer) error {
	stop := context.AfterFunc(ctx, func() {
		if err := c.Abort(); err != nil {
			fmt.Fprintln(os.Stderr, "durable-agent: abort:", err)
		}
	})
	defer stop()
	for ev := range c.Events() {
		if err := p.print(ev); err != nil {
			return err
		}
		switch ev.(type) {
		case durable.RunAnswered, durable.RunAborted, durable.RunFailed:
			return runErr(ev)
		}
	}
	return c.Close()
}

func runErr(ev durable.Event) error {
	switch ev := ev.(type) {
	case durable.RunAborted:
		return errors.New("answer aborted")
	case durable.RunFailed:
		err := errors.New(ev.Failure)
		if ev.Kind == durable.FailureUsageLimit {
			return fmt.Errorf("%w\nSee your usage at %s", err, chatgpt.UsageURL)
		}
		return err
	}
	return nil
}

func closeConv(c *durable.Conv, err *error) {
	if cerr := c.Close(); *err == nil {
		*err = cerr
	}
}

func show(arg string) error {
	id, err := durable.ParseID(arg)
	if err != nil {
		return err
	}
	h, err := harness()
	if err != nil {
		return err
	}
	defer h.Close()

	c, err := h.Read(id, durable.Window{})
	if err != nil {
		return err
	}
	for _, r := range c.Runs {
		answer, ok := r.Answer()
		for i, turn := range r.Turns {
			showCompactions(r, i)
			for _, in := range turn.Inputs {
				fmt.Printf("user: %s\n", in.Text)
			}
			for n, a := range turn.Attempts {
				if a.Failure != "" {
					fmt.Printf("  attempt %d failed: %s\n", n+1, a.Failure)
				}
			}
			last := turn.Attempts[len(turn.Attempts)-1].Answer
			if i == len(r.Turns)-1 && (ok || last.StopReason != model.Stop) {
				break
			}
			if text := last.Text(); text != "" {
				fmt.Printf("assistant (%s): %s\n", asked(last.Model, r.Effort), text)
			}
			showCalls(turn.Calls)
		}
		if r.StopReason == "" {
			showCompactions(r, len(r.Turns))
			fmt.Printf("assistant (%s): unfinished; run durable-agent resume %s\n", asked(r.Model, r.Effort), id)
			for _, in := range r.Waiting {
				fmt.Printf("  waiting: %s\n", inputText(in))
			}
			continue
		}
		if ok {
			fmt.Printf("assistant (%s, %s): %s\n", asked(answer.Model, r.Effort), answer.StopReason, answer.Text())
			showCalls(r.Turns[len(r.Turns)-1].Calls)
		}
		showCompactions(r, len(r.Turns))
		if r.Failure != "" {
			fmt.Printf("  run failed: %s\n", r.Failure)
		}
		for _, in := range r.Dropped {
			fmt.Printf("  not sent: %s\n", inputText(in))
		}
	}
	return nil
}

// asked names a model and, when the run set one, the effort it asked at.
func asked(slug string, effort model.Effort) string {
	if effort == "" {
		return slug
	}
	return fmt.Sprintf("%s, %s effort", slug, effort)
}

// inputText returns an input as the user typed it.
func inputText(in durable.Input) string {
	if in.Compact {
		return strings.TrimSpace("/compact " + in.Text)
	}
	return in.Text
}

func showCompactions(r durable.Run, before int) {
	first := true
	for _, cp := range r.Compactions {
		if cp.Before != before {
			continue
		}
		switch {
		case !first:
			fmt.Println("compacted: another part of the older turns")
		case cp.Reason == durable.CompactThreshold:
			fmt.Println("compacted: the conversation neared the model's context window")
		case cp.Reason == durable.CompactOverflow:
			fmt.Println("compacted: a request did not fit in the model's context window")
		default:
			fmt.Printf("user: %s\n", inputText(durable.Input{Compact: true, Text: cp.Focus}))
		}
		first = false
		for n, a := range cp.Attempts {
			if a.Failure != "" {
				fmt.Printf("  attempt %d failed: %s\n", n+1, a.Failure)
			}
		}
		if summary, ok := cp.Summary(); ok {
			fmt.Printf("summary (%s):\n%s\n", asked(r.Model, r.Effort), indent(summary, "  "))
		}
	}
}

func showCalls(calls []durable.Call) {
	for _, c := range calls {
		fmt.Printf("  tool %s %s\n", c.Call.Name, c.Call.Arguments)
		if c.Result == nil {
			fmt.Println("    (no result yet)")
			continue
		}
		fmt.Println(indent(c.Result.Text, "    "))
	}
}

func indent(s, prefix string) string {
	return prefix + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n"+prefix)
}

type printer struct {
	open    io.Writer
	shown   map[string]bool
	waiting map[durable.InputID]string
}

func (p *printer) print(ev durable.Event) error {
	switch ev := ev.(type) {
	case durable.AttemptStarted:
		if ev.Attempt == 1 {
			return nil
		}
		p.endLine()
		_, err := fmt.Fprintf(os.Stderr, "retrying: attempt %d\n", ev.Attempt)
		return err
	case durable.Text:
		return p.write(os.Stdout, ev.Delta.Text)
	case durable.CallStarted:
		p.endLine()
		again := ""
		if ev.Execution > 1 {
			again = " (again)"
		}
		_, err := fmt.Fprintf(os.Stderr, "→ %s %s%s\n", ev.Call.Name, ev.Call.Arguments, again)
		return err
	case durable.CallOutput:
		if p.shown == nil {
			p.shown = map[string]bool{}
		}
		p.shown[ev.CallID] = true
		return p.write(os.Stderr, ev.Text)
	case durable.CallEnded:
		r := ev.Result
		p.endLine()
		status := "done"
		if r.IsError {
			status = "failed"
		}
		if _, err := fmt.Fprintf(os.Stderr, "← %s %s\n", r.Name, status); err != nil {
			return err
		}
		if !p.shown[r.CallID] || r.IsError {
			_, err := fmt.Fprintln(os.Stderr, indent(r.Text, "  "))
			return err
		}
	case durable.InputQueued:
		if p.waiting == nil {
			p.waiting = map[durable.InputID]string{}
		}
		text := inputText(durable.Input{Compact: ev.Compact, Text: ev.Text})
		p.waiting[ev.Input] = text
		return p.line("waiting: " + text)
	case durable.Compacting:
		switch {
		case ev.Attempt > 1:
			return p.line(fmt.Sprintf("compacting: retrying, attempt %d", ev.Attempt))
		case ev.Reason == durable.CompactThreshold:
			return p.line("compacting: the conversation nears the model's context window, so older turns become a summary")
		case ev.Reason == durable.CompactOverflow:
			return p.line("compacting: the request did not fit in the model's context window, so older turns become a summary")
		}
		return p.line("compacting: summarizing older turns")
	case durable.Compacted:
		return p.line("compacted. Later requests send this summary in place of the older turns:\n" + indent(ev.Summary, "  "))
	case durable.InputJoined:
		if text, ok := p.waiting[ev.Input]; ok {
			delete(p.waiting, ev.Input)
			return p.line("sent: " + text)
		}
	case durable.InputDropped:
		text, ok := p.waiting[ev.Input]
		delete(p.waiting, ev.Input)
		if !ok {
			text = "(an input)"
		}
		return p.line("not sent: " + text)
	case durable.RunAnswered, durable.RunFailed, durable.RunAborted:
		p.endLine()
	}
	return nil
}

func (p *printer) line(text string) error {
	p.endLine()
	_, err := fmt.Fprintln(os.Stderr, text)
	return err
}

func (p *printer) write(w io.Writer, text string) error {
	if text == "" {
		return nil
	}
	p.open = nil
	if !strings.HasSuffix(text, "\n") {
		p.open = w
	}
	_, err := io.WriteString(w, text)
	return err
}

func (p *printer) endLine() {
	if p.open != nil {
		fmt.Fprintln(p.open)
		p.open = nil
	}
}

func harness() (*durable.Harness, error) {
	c, err := client()
	if err != nil {
		return nil, err
	}
	dir, err := home.Dir()
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return durable.Open(dir, c, durable.Config{Instructions: instructions, Tools: tool.Coding(), Dir: cwd, ContextWindow: c.ContextWindow, Efforts: c.Efforts})
}

func client() (*chatgpt.Client, error) {
	dir, err := home.Dir()
	if err != nil {
		return nil, err
	}
	return chatgpt.New(auth.NewStore(dir).AccessToken), nil
}

func openBrowser(url string) {
	fmt.Printf("Sign in with ChatGPT in your browser. If it does not open, visit:\n\n  %s\n\n", url)

	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	_ = exec.Command(opener, url).Start()
}
