package auth

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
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

func TestSaveTokens(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "iona") // does not exist yet
	s := NewStore(dir)
	want := Tokens{
		ClientID: "oaiapp_test", Access: "at", Refresh: "rt", IDToken: "it",
		Expires: time.Date(2026, 10, 27, 15, 0, 0, 0, time.UTC),
	}
	if err := s.SaveTokens(Tokens{ClientID: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveTokens(want); err != nil {
		t.Fatal(err)
	}

	got, err := s.Tokens()
	if err != nil {
		t.Fatal(err)
	}
	if !got.Expires.Equal(want.Expires) {
		t.Errorf("Expires = %v, want %v", got.Expires, want.Expires)
	}
	got.Expires, want.Expires = time.Time{}, time.Time{}
	if got != want {
		t.Errorf("Tokens() = %+v, want %+v", got, want)
	}

	assertMode(t, dir, fs.ModeDir|0o700)
	assertMode(t, filepath.Join(dir, "auth.json"), 0o600)

	assertMode(t, filepath.Join(dir, "client-id"), 0o600)

	// The temporary files are renamed away, not left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"auth.json", "client-id"}) {
		t.Errorf("store holds %v, want auth.json and client-id", names)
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
