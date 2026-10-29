package durable

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
