package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"syscall"
	"time"
)

// defaultTimeout is how long a bash call may run when the model sets no
// timeout.
const defaultTimeout = 120 * time.Second

// Bash runs a command. A command can do anything, so a call cut off by a
// crash is never run again.
var Bash = Tool{
	Name: "bash",
	Description: "Run a command with bash -c in the working directory. Standard output and error are merged, " +
		"and you see the last 2000 lines or 50 KiB. A nonzero exit code makes the result an error. " +
		"timeout is in seconds; null means 120. A command still running at its timeout is killed with its children. " +
		"Processes it leaves running in the background are killed when it exits, and the result is an error.",
	Parameters: json.RawMessage(`{
		"type": "object",
		"properties": {
			"command": {"type": "string"},
			"timeout": {"type": ["integer", "null"]}
		},
		"required": ["command", "timeout"],
		"additionalProperties": false
	}`),
	Replay: Unsafe,
	Keep:   Tail,
	Run:    runBash,
}

func runBash(ctx context.Context, env Env, args json.RawMessage, out io.Writer) error {
	var a struct {
		Command string `json:"command"`
		Timeout *int   `json:"timeout"`
	}
	if err := decode(args, &a); err != nil {
		return err
	}
	timeout := defaultTimeout
	switch {
	case a.Command == "":
		return errors.New("command is empty")
	case a.Timeout != nil && *a.Timeout < 1:
		return fmt.Errorf("timeout %d is not a positive number of seconds", *a.Timeout)
	case a.Timeout != nil:
		timeout = time.Duration(*a.Timeout) * time.Second
	}

	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, "bash", "-c", a.Command)
	cmd.Dir = env.Dir
	// The same writer for both, so exec calls Write from one goroutine.
	cmd.Stdout, cmd.Stderr = out, out
	// Its own process group, so a cancel kills the children it started too:
	// killing only bash would leave them running and holding the output.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	// A child left running in the background keeps the output pipe open.
	// After the command exits, wait this long for it, then stop reading.
	cmd.WaitDelay = time.Second

	err := cmd.Run()
	// Nothing the call started outlives it: once its result is stored, no
	// process may still be changing files, and a Ctrl-C could not reach one.
	// pi lets such a process run. A process that leaves the group, as setsid
	// does, still escapes.
	left := false
	if cmd.Process != nil {
		left = syscall.Kill(-cmd.Process.Pid, 0) == nil // bash is gone; any member is a child it left
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	var exit *exec.ExitError
	var failure error
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case tctx.Err() != nil:
		return fmt.Errorf("timed out after %s; the command and its children were killed", timeout)
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		// ErrWaitDelay: bash succeeded, and a child it left held the output.
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		failure = fmt.Errorf("exit code %d", exit.ExitCode())
	default:
		return err // killed by a signal, or bash did not start
	}
	if left {
		failure = errors.Join(failure, errors.New("the command left processes running in the background; they were killed"))
	}
	return failure
}
