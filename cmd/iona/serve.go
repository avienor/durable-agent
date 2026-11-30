package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/avienor/iona/internal/appserver"
	"github.com/avienor/iona/internal/durable"
	"github.com/avienor/iona/internal/home"
)

// serve holds the owner's one conversation open and serves it to the app on
// -addr until Ctrl-C or SIGTERM (ADR-0017). The file current in Iona's
// directory names the conversation, so a restart goes on with it (ADR-0010).
// Stopping leaves a run going on unfinished, and the next serve goes on with
// it.
func serve(ctx context.Context, args []string) (err error) {
	// A service manager stops serve with SIGTERM, which then closes the
	// conversation as Ctrl-C does.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	addr := flags.String("addr", "127.0.0.1:7777", "the address to listen on, one the phone reaches over the private network")
	slug := flags.String("model", "", "the model to ask; iona models lists them. Default: the conversation's last, or "+defaultModel)
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if flags.NArg() != 0 {
		return errors.New(usage)
	}
	dir, err := home.Dir()
	if err != nil {
		return err
	}
	lock, err := lockServe(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	// It listens first, so a serve that cannot listen leaves current alone.
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	defer ln.Close()

	h, err := harness()
	if err != nil {
		return err
	}
	defer h.Close()
	c, err := openCurrent(h, filepath.Join(dir, "current"), *slug)
	if err != nil {
		return err
	}
	defer closeConv(c, &err)
	fmt.Fprintf(os.Stderr, "serving conversation %s on %s. Ctrl-C stops.\n", c.ID(), ln.Addr())
	return appserver.Serve(ctx, ln, h, c)
}

// lockServe takes an exclusive flock on serve.lock in dir, or fails if
// another iona serve holds it. A second serve could otherwise find that the
// conversation current names has no input stored yet and replace current.
// Closing the file releases the lock.
func lockServe(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "serve.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("another iona serve is running: stop it and try again")
		}
		return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
	}
	return f, nil
}

// openCurrent opens the conversation the file at path names, or a new one
// whose ID it writes there. A conversation is stored with its first input,
// so an ID written for one that never got an input names nothing, and a new
// conversation takes its place.
func openCurrent(h *durable.Harness, path, slug string) (*durable.Conv, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		id, err := durable.ParseID(strings.TrimSpace(string(data)))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		c, err := h.Open(id, slug)
		if !errors.Is(err, durable.ErrNotFound) {
			return c, err
		}
	}
	if slug == "" {
		slug = defaultModel
	}
	c, err := h.Open(durable.ID{}, slug)
	if err != nil {
		return nil, err
	}
	if err := replaceFile(path, c.ID().String()+"\n"); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// replaceFile writes a temporary file next to path and renames it over
// path, so a crash leaves the old ID or the new one, never half of either.
func replaceFile(path, text string) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
