package durable

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrBusy matches the error for a conversation another process is running.
var ErrBusy = errors.New("busy")

// lock takes the conversation's lock, or fails with ErrBusy if another
// process holds it. The kernel releases a flock when its process dies, so a
// free lock on a conversation with an unfinished attempt means the process
// that started the attempt crashed. Lock files are never deleted: another
// process may have one open.
func (h *Harness) lock(id ID) (unlock func(), err error) {
	dir := filepath.Join(h.dir, "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, id.s+".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("conversation %s is %w", id, ErrBusy)
		}
		return nil, fmt.Errorf("lock conversation %s: %w", id, err)
	}
	return func() { f.Close() }, nil // closing the file releases the lock
}

// noneRunning fails with ErrBusy if a process holds the lock of any
// conversation in dir. Testing a lock takes it for a moment, so a process
// that opens a conversation just then fails as busy.
func noneRunning(dir string) error {
	locks := filepath.Join(dir, "locks")
	entries, err := os.ReadDir(locks)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".lock")
		if !ok {
			continue
		}
		f, err := os.OpenFile(filepath.Join(locks, e.Name()), os.O_RDWR, 0)
		if err != nil {
			return err
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("conversation %s is %w: stop the Iona that runs it, such as iona telegram, and try again", id, ErrBusy)
		}
		if err != nil {
			return fmt.Errorf("lock conversation %s: %w", id, err)
		}
	}
	return nil
}
