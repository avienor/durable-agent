// Command iona is Iona's command-line frontend. It parses arguments, calls
// the core packages and prints results; the work happens in internal/.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"

	"github.com/avienor/iona/internal/auth"
	"github.com/avienor/iona/internal/home"
)

const usage = "usage: iona login | iona logout"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "iona:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 1 {
		return errors.New(usage)
	}

	// Ctrl-C cancels ctx, so a waiting login stops and frees its port.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	switch args[0] {
	case "login":
		return login(ctx)
	case "logout":
		return logout(ctx)
	default:
		return fmt.Errorf("unknown command %q\n%s", args[0], usage)
	}
}

func login(ctx context.Context) error {
	dir, err := home.Dir()
	if err != nil {
		return err
	}
	store := auth.NewStore(dir)
	hostID, err := store.HostID()
	if err != nil {
		return err
	}
	clientID, err := store.ClientID()
	if err != nil {
		return err
	}

	tokens, err := auth.Login(ctx, auth.LoginOptions{
		HostID:    hostID,
		ClientID:  clientID,
		AgentName: "Iona",
		OpenURL:   openBrowser,
	})
	if err != nil {
		return err
	}
	if err := store.SaveTokens(tokens); err != nil {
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
