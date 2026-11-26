// Command iona is Iona's command-line frontend. It parses arguments, calls
// the core packages and prints results; the work happens in internal/.
package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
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
	"syscall"

	"github.com/avienor/iona/internal/auth"
	"github.com/avienor/iona/internal/durable"
	"github.com/avienor/iona/internal/home"
	"github.com/avienor/iona/internal/model"
	"github.com/avienor/iona/internal/telegram"
	"github.com/avienor/iona/internal/tool"
)

const usage = "usage: iona login | iona logout | iona models | iona chat [-model slug] [-c id] | iona ask [-model slug] [-c id] question | iona show id | iona resume id | iona telegram"

// defaultModel is the model a new conversation asks without -model: the one in
// OpenAI's plan-usage example. iona models lists the others.
const defaultModel = "gpt-6.1-sol"

// instructions tell the model who Iona is. They go with every request.
//
//go:embed instructions.md
var instructions string

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "iona:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "login", "logout", "models", "telegram":
		if len(rest) != 0 {
			return errors.New(usage)
		}
	case "show", "resume":
		if len(rest) != 1 {
			return errors.New(usage)
		}
	}

	// Ctrl-C cancels ctx, so a waiting login stops and frees its port, and
	// an answer stops streaming.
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
		return chat(rest)
	case "ask":
		return ask(ctx, rest)
	case "show":
		return show(rest[0])
	case "resume":
		return resume(ctx, rest[0])
	case "telegram":
		return serveTelegram(ctx)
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
		AgentName: "Iona",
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

// ask asks a question in a new conversation, or with -c in an existing one,
// and prints the answer as it streams in. Text that arrived stays printed
// whatever stops the answer; the error then says why it stopped.
func ask(ctx context.Context, args []string) (err error) {
	flags := flag.NewFlagSet("ask", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // the error returned below says it once
	slug := flags.String("model", "", "the model to ask; iona models lists them. Default: the conversation's last, or "+defaultModel)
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
	c, err := h.Open(id, slugFor)
	if err != nil {
		return err
	}
	defer closeConv(c, &err)

	fmt.Fprintln(os.Stderr, "conversation", c.ID())
	return askIn(ctx, h, c, question)
}

// askIn sends question in c as a run of its own and prints that run. Runs
// that were cut off go on first. If one ends without an answer, the question
// is not sent, as an input waiting on such a run is not.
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

// chat keeps a conversation open, a new one or with -c an existing one,
// sends it each line read, and prints its runs as they go. A line typed
// during a run steers it. Ctrl-C stops the run going on and keeps chat
// open; Ctrl-D leaves. Leaving during a run leaves it unfinished, and the
// next chat -c, ask -c or resume goes on with it.
func chat(args []string) (err error) {
	flags := flag.NewFlagSet("chat", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	slug := flags.String("model", "", "the model to ask; iona models lists them. Default: the conversation's last, or "+defaultModel)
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
	c, err := h.Open(id, slugFor)
	if err != nil {
		return err
	}
	defer closeConv(c, &err)

	// Each Ctrl-C reaches this channel rather than ending the process.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)

	fmt.Fprintf(os.Stderr, "conversation %s: each line is sent. Ctrl-C stops a run, Ctrl-D leaves.\n", c.ID())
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
			if _, err := c.Send(durable.Input{Text: line}); err != nil {
				return err
			}
		case <-interrupts:
			if err := c.Abort(); err != nil {
				return err
			}
		case err := <-printed:
			return err // the events ended: the deferred Close says why
		}
	}
}

// printRuns prints c's events until they end, with a line saying why each
// run ended, unless the model answered.
func printRuns(c *durable.Conv) error {
	var p printer
	for ev := range c.Events() {
		if err := p.print(ev); err != nil {
			return err
		}
		if err := runErr(ev); err != nil {
			if err := p.line("iona: " + err.Error()); err != nil {
				return err
			}
		}
	}
	return nil
}

// leave closes c once the user is done, waits until its last event is
// printed, and says how to go on with a run left unfinished.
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
		fmt.Fprintf(os.Stderr, "the run is unfinished; iona chat -c %s goes on with it\n", c.ID())
	}
	return nil
}

// runGoesOn reports whether the conversation's last run has not ended.
func runGoesOn(h *durable.Harness, id durable.ID) (bool, error) {
	conv, err := h.Read(id)
	if errors.Is(err, durable.ErrNotFound) {
		return false, nil // left before the first line: nothing was stored
	}
	if err != nil {
		return false, err
	}
	return conv.Runs[len(conv.Runs)-1].StopReason == "", nil
}

// readLines sends each line of r, without its newline, and closes the
// channel at the end of r. ended then gives nil, or the error that stopped
// the reading before the end.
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

// target returns the conversation that -c names, or the zero ID for a new
// one, and the model that -model names, which a new conversation needs.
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

// resume goes on with a run that a crash or a leave cut off, and prints the
// rest of it.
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
	c, err := h.Open(id, "")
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

// finish prints c's runs until none goes on. A run's answer can start the
// next run with the inputs that waited on it, in the commit that ends it, so
// the store says whether another run follows. It stops at the first run that
// ends without an answer, which starts no other, and returns why it ended.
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

// follow prints c's events until a run ends, and returns why it ended, unless
// the model answered. Ctrl-C aborts the run going on.
func follow(ctx context.Context, c *durable.Conv, p *printer) error {
	stop := context.AfterFunc(ctx, func() {
		if err := c.Abort(); err != nil {
			fmt.Fprintln(os.Stderr, "iona: abort:", err)
		}
	})
	defer stop()
	for ev := range c.Events() {
		if err := p.print(ev); err != nil {
			return err // closing leaves the run unfinished, to go on with later
		}
		switch ev.(type) {
		case durable.RunAnswered, durable.RunAborted, durable.RunFailed:
			return runErr(ev)
		}
	}
	return c.Close() // the events ended before the run did: Close says why
}

// runErr returns why a run ended, for an event that ends one without an
// answer, and nil for any other event.
func runErr(ev durable.Event) error {
	switch ev := ev.(type) {
	case durable.RunAborted:
		return errors.New("answer aborted")
	case durable.RunFailed:
		err := errors.New(ev.Failure)
		if ev.Kind == durable.FailureUsageLimit {
			return fmt.Errorf("%w\nSee your usage at %s", err, model.UsageURL)
		}
		return err
	}
	return nil
}

// closeConv closes c, and sets *err to Close's error if nothing failed
// before.
func closeConv(c *durable.Conv, err *error) {
	if cerr := c.Close(); *err == nil {
		*err = cerr
	}
}

// show prints a conversation: each input where it joined, the attempts that
// failed, the answer, the inputs still waiting, and those that were never
// sent.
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

	c, err := h.Read(id)
	if err != nil {
		return err
	}
	for _, r := range c.Runs {
		answer, ok := r.Answer()
		for i, turn := range r.Turns {
			for _, in := range turn.Inputs {
				fmt.Printf("user: %s\n", in.Text())
			}
			for n, a := range turn.Attempts {
				if a.Failure != "" {
					fmt.Printf("  attempt %d failed: %s\n", n+1, a.Failure)
				}
			}
			last := turn.Attempts[len(turn.Attempts)-1].Answer
			// An unfinished run's last turn is shown when it stopped to call
			// tools, so a call that is running or was cut off shows too.
			if i == len(r.Turns)-1 && (ok || last.StopReason != model.Stop) {
				break
			}
			if text := last.Text(); text != "" {
				fmt.Printf("assistant (%s): %s\n", last.Model, text)
			}
			showCalls(turn.Calls)
		}
		if !ok {
			fmt.Printf("assistant: unfinished; run iona resume %s\n", id)
			for _, in := range r.Waiting {
				fmt.Printf("  waiting: %s\n", in.Text())
			}
			continue
		}
		fmt.Printf("assistant (%s, %s): %s\n", answer.Model, answer.StopReason, answer.Text())
		if len(r.Turns) > 0 {
			showCalls(r.Turns[len(r.Turns)-1].Calls)
		}
		if r.Failure != "" {
			fmt.Printf("  run failed: %s\n", r.Failure)
		}
		for _, in := range r.Dropped {
			fmt.Printf("  not sent: %s\n", in.Text())
		}
	}
	return nil
}

// showCalls prints a turn's tool calls, each with what the model read of
// its result.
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

// printer shows a run as it goes: each retry and the tool calls on stderr,
// the model's text on stdout. Everything is printed once it is committed,
// before the attempt or call ends, so after a retry stdout also holds the
// failed attempt's text; the "retrying" line on stderr marks where it
// stopped.
type printer struct {
	open    io.Writer                  // the stream whose last line has not ended; nil if none
	shown   map[string]bool            // calls whose output was printed
	waiting map[durable.InputID]string // inputs reported as queued, by text
}

func (p *printer) print(ev durable.Event) error {
	switch ev := ev.(type) {
	case durable.AttemptStarted:
		if ev.Attempt == 1 {
			return nil // a new turn needs no line of its own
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
			// What the model read, when its output was not shown or it
			// carries Iona's notes.
			_, err := fmt.Fprintln(os.Stderr, indent(r.Text, "  "))
			return err
		}
	case durable.InputQueued:
		if p.waiting == nil {
			p.waiting = map[durable.InputID]string{}
		}
		p.waiting[ev.Input] = ev.Text
		return p.line("waiting: " + ev.Text)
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

// line prints a line of its own on stderr.
func (p *printer) line(text string) error {
	p.endLine()
	_, err := fmt.Fprintln(os.Stderr, text)
	return err
}

// write prints text to w, keeping track of whether it ended its line.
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

// endLine ends the last line printed, on the stream it was printed to, if
// it has not ended. The model's text goes to stdout and a call's output to
// stderr, and either may be redirected.
func (p *printer) endLine() {
	if p.open != nil {
		fmt.Fprintln(p.open)
		p.open = nil
	}
}

// harness opens the durable harness in Iona's directory, with the four
// built-in tools and no turn limit: the user watches the run and can stop
// it. A new conversation's tools run in the current directory. Its model
// client signs requests with the stored tokens, but asks for them only when
// it sends one, so show works signed out.
func harness() (*durable.Harness, error) {
	dir, err := home.Dir()
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return durable.Open(dir, model.New(auth.NewStore(dir).AccessToken), durable.Config{Instructions: instructions, Tools: tool.Coding(), Dir: cwd})
}

// client returns a model client that signs its requests with the stored
// tokens, refreshing them when needed.
func client() (*model.Client, error) {
	dir, err := home.Dir()
	if err != nil {
		return nil, err
	}
	return model.New(auth.NewStore(dir).AccessToken), nil
}

// telegramConfig is telegram-config.json in Iona's directory.
type telegramConfig struct {
	Token string `json:"token"`    // the bot's token, from BotFather
	Owner int64  `json:"owner_id"` // the owner's Telegram user ID; 0 answers nobody
}

// serveTelegram answers the owner on Telegram until Ctrl-C or SIGTERM. New
// conversations' tools run in the current directory.
func serveTelegram(ctx context.Context) (err error) {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM) // how systemd stops a service
	defer stop()
	dir, err := home.Dir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "telegram-config.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no %s; write it with {\"token\": \"<from BotFather>\", \"owner_id\": 0}, start iona telegram, write to the bot, and set owner_id to the user ID the log shows", path)
	}
	if err != nil {
		return err
	}
	var cfg telegramConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if cfg.Token == "" {
		return fmt.Errorf("%s has no token", path)
	}
	switch {
	case cfg.Owner < 0: // a group's chat ID; answers would go to the group
		return fmt.Errorf("%s: owner_id %d is a group's ID; use your own user ID, which the log shows with owner_id 0", path, cfg.Owner)
	case cfg.Owner == 0:
		fmt.Fprintln(os.Stderr, "iona: owner_id is 0, so nobody is answered; each sender's user ID is logged")
	}

	h, err := harness()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, h.Close()) }()
	return telegram.Run(ctx, telegram.Config{
		Token:     cfg.Token,
		Owner:     cfg.Owner,
		Harness:   h,
		Model:     defaultModel,
		StateFile: filepath.Join(dir, "telegram.json"),
		Log:       os.Stderr,
	})
}

// openBrowser prints url, then tries to open it in the default browser.
// The URL is printed first so the user can still sign in when no browser
// opens, for example over SSH.
func openBrowser(url string) {
	fmt.Printf("Sign in with ChatGPT in your browser. If it does not open, visit:\n\n  %s\n\n", url)

	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	// Ignore the error: the printed URL is the fallback.
	_ = exec.Command(opener, url).Start()
}
