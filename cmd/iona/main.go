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
	"github.com/avienor/iona/internal/home"
	"github.com/avienor/iona/internal/model"
)

const usage = "usage: iona login | iona logout | iona models | iona ask [-model slug] question"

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
	if cmd != "ask" && len(rest) > 0 {
		return errors.New(usage)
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

// ask prints the answer as it streams in. Text that arrived stays printed
// whatever stops the answer; the error then says why it stopped.
func ask(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("ask", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // the error returned below says it once
	slug := flags.String("model", defaultModel, "the model to ask; iona models lists them")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	question := strings.Join(flags.Args(), " ")
	if question == "" {
		return errors.New(usage)
	}

	c, err := client()
	if err != nil {
		return err
	}
	answer, err := c.Turn(ctx, model.Request{
		Model:    *slug,
		Messages: []model.Message{model.UserText(question)},
	}, func(d model.TextDelta) error {
		_, err := io.WriteString(os.Stdout, d.Text)
		return err
	})
	if answer.Text() != "" {
		fmt.Println()
	}
	if errors.Is(err, model.ErrUsageLimit) {
		return fmt.Errorf("%w\nSee your usage at %s", err, usageURL)
	}
	return err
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
