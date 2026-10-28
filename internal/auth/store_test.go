package auth

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestHostIDIsKept(t *testing.T) {
	s := NewStore(t.TempDir())
	first, err := s.HostID()
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.HostID()
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Errorf("HostID() changed from %q to %q", first, second)
	}
}

func TestHostIDRejectsGarbage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "host-id"), []byte("not-a-host-id\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(dir).HostID(); err == nil {
		t.Error("HostID() accepted a malformed host-id file")
	}
}

func TestTokensSignedOut(t *testing.T) {
	_, err := NewStore(t.TempDir()).Tokens()
	if !errors.Is(err, ErrSignedOut) {
		t.Errorf("Tokens() error = %v, want ErrSignedOut", err)
	}
}

func assertMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode(); got != want {
		t.Errorf("%s has mode %v, want %v", filepath.Base(path), got, want)
	}
}
