// Command iona is Iona's command-line frontend. It parses arguments, calls
// the core packages and prints results; the work happens in internal/.
package main

import (
	"context"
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

	"github.com/avienor/iona/internal/auth"
	"github.com/avienor/iona/internal/durable"
	"github.com/avienor/iona/internal/home"
	"github.com/avienor/iona/internal/model"
)

const usage = "usage: iona login | iona logout | iona models | iona ask [-model slug] [-c id] question | iona show id | iona resume id"

// defaultModel is the model iona ask uses without -model: the one in
// OpenAI's plan-usage example. iona models lists the others.
const defaultModel = "gpt-6.1-sol"

// usageURL is where the user sees their ChatGPT plan usage.
const usageURL = "https://chatgpt.com/settings/usage"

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
	case "login", "logout", "models":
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
func ask(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("ask", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // the error returned below says it once
	slug := flags.String("model", defaultModel, "the model to ask; iona models lists them")
	conv := flags.String("c", "", "the conversation to continue")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	question := strings.Join(flags.Args(), " ")
	if question == "" {
		return errors.New(usage)
	}
	var id durable.ID
	if *conv != "" {
		var err error
		if id, err = durable.ParseID(*conv); err != nil {
			return err
		}
	}

	h, err := harness()
	if err != nil {
		return err
	}
	defer h.Close()

	var p printer
	// A new conversation's ID is printed by Begin; explain needs only the
	// ID given with -c.
	_, err = h.Ask(ctx, durable.Question{Conversation: id, Text: question, Model: *slug}, p.output())
	p.endLine()
	return explain(id, err)
}

// resume finishes a run that a crash cut off and prints the rest of it.
func resume(ctx context.Context, arg string) error {
	id, err := durable.ParseID(arg)
	if err != nil {
		return err
	}
	h, err := harness()
	if err != nil {
		return err
	}
	defer h.Close()

	var p printer
	found, err := h.Resume(ctx, id, p.output())
	p.endLine()
	if err == nil && !found {
		fmt.Println("nothing to resume")
	}
	return explain(id, err)
}

// show prints a conversation: each question, the attempts that failed to
// answer it, and the answer.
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
		fmt.Printf("user: %s\n", r.Question.Text())
		for i, a := range r.Attempts {
			if a.Failure != "" {
				fmt.Printf("  attempt %d failed: %s\n", i+1, a.Failure)
			}
		}
		answer, ok := r.Answer()
		if !ok {
			fmt.Printf("assistant: unfinished; run iona resume %s\n", id)
			continue
		}
		fmt.Printf("assistant (%s, %s): %s\n", answer.Model, answer.StopReason, answer.Text())
	}
	return nil
}

// printer shows a run as it goes: the conversation's ID and each retry on
// stderr, the answer's text on stdout. Text is printed once it is committed,
// before the attempt ends, so after a retry stdout also holds the failed
// attempt's text; the "retrying" line on stderr marks where it stopped.
type printer struct {
	midLine bool // stdout has text after its last newline
}

func (p *printer) output() durable.Output {
	return durable.Output{
		Begin: func(id durable.ID, attempt int) error {
			if attempt == 1 {
				_, err := fmt.Fprintln(os.Stderr, "conversation", id)
				return err
			}
			p.endLine()
			_, err := fmt.Fprintf(os.Stderr, "retrying: attempt %d\n", attempt)
			return err
		},
		Text: func(d model.TextDelta) error {
			if d.Text == "" {
				return nil
			}
			p.midLine = !strings.HasSuffix(d.Text, "\n")
			_, err := io.WriteString(os.Stdout, d.Text)
			return err
		},
	}
}

// endLine ends the answer's last line, if it has one.
func (p *printer) endLine() {
	if p.midLine {
		fmt.Println()
		p.midLine = false
	}
}

// explain adds to err what the user can do about it.
func explain(id durable.ID, err error) error {
	switch {
	case errors.Is(err, model.ErrUsageLimit):
		return fmt.Errorf("%w\nSee your usage at %s", err, usageURL)
	case errors.Is(err, durable.ErrUnfinishedRun):
		return fmt.Errorf("%w; run iona resume %s", err, id)
	default:
		return err
	}
}

// harness opens the durable harness in Iona's directory. Its model client
// signs requests with the stored tokens, but asks for them only when it
// sends one, so show works signed out.
func harness() (*durable.Harness, error) {
	dir, err := home.Dir()
	if err != nil {
		return nil, err
	}
	return durable.Open(dir, model.New(auth.NewStore(dir).AccessToken))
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
