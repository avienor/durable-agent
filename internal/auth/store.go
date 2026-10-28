package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"uuid"
)

// ErrSignedOut means no tokens are stored.
var ErrSignedOut = errors.New("not signed in; run iona login")

// Store keeps sign-in state in a directory, normally ~/.iona:
//
//	auth.json  the tokens, readable only by the user
//	client-id  the client OpenAI issued, kept across sign-outs
//	host-id    the ext_agent_host_id, kept across sign-outs
//	auth.lock  held while the tokens are refreshed or revoked
type Store struct {
	dir string
}

func NewStore(dir string) Store {
	return Store{dir: dir}
}

// HostID returns this installation's host ID, creating it on first use.
func (s Store) HostID() (string, error) {
	path := filepath.Join(s.dir, "host-id")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		id := NewHostID()
		return id, s.write("host-id", []byte(id+"\n"))
	}
	if err != nil {
		return "", err
	}

	id := strings.TrimSpace(string(data))
	if _, err := uuid.Parse(strings.TrimPrefix(id, "urn:uuid:")); err != nil || !strings.HasPrefix(id, "urn:uuid:") {
		return "", fmt.Errorf("%s does not hold a host ID (urn:uuid:...): %q", path, id)
	}
	return id, nil
}

// Tokens returns the stored tokens, or ErrSignedOut if there are none.
func (s Store) Tokens() (Tokens, error) {
	data, err := os.ReadFile(filepath.Join(s.dir, "auth.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return Tokens{}, ErrSignedOut
	}
	if err != nil {
		return Tokens{}, err
	}

	var t Tokens
	if err := json.Unmarshal(data, &t); err != nil {
		return Tokens{}, fmt.Errorf("read auth.json: %w", err)
	}
	if t.ClientID, err = s.ClientID(); err != nil {
		return Tokens{}, err
	}
	// Tokens without their client can never be refreshed or revoked.
	if t.ClientID == "" {
		return Tokens{}, fmt.Errorf("%w (client-id is missing)", ErrSignedOut)
	}
	return t, nil
}

// ClientID returns the client OpenAI issued at the last sign-in, or "" if
// Iona has never signed in.
func (s Store) ClientID() (string, error) {
	data, err := os.ReadFile(filepath.Join(s.dir, "client-id"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
}

// SaveTokens replaces the stored tokens and the client ID they belong to.
func (s Store) SaveTokens(t Tokens) error {
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	if err := s.write("client-id", []byte(t.ClientID+"\n")); err != nil {
		return err
	}
	return s.write("auth.json", append(data, '\n'))
}

// write replaces a file in the store atomically: it writes a temporary file
// next to it and renames that over the old one, so a crash mid-write leaves
// either the old file or the new one, never half of each. Files are created
// readable only by the user, since auth.json holds secrets.
func (s Store) write(name string, data []byte) (err error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, "."+name+".tmp-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	// Flush to disk before the rename, or a crash could leave the new name
	// pointing at an empty file.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(s.dir, name))
}
