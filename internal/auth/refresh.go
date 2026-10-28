package auth

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// refreshMargin is how long before expiry AccessToken refreshes, so a token
// it returns does not expire while a request is on its way.
const refreshMargin = 5 * time.Minute

// signInAgain lists the token endpoint's error codes that mean the refresh
// token can never work again.
var signInAgain = []string{
	"invalid_grant", "invalid_refresh_token", "token_expired",
	"refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused",
}

// AccessToken returns an access token that stays valid for at least a few
// more minutes, refreshing the stored tokens first when needed.
//
// Refresh tokens rotate: each refresh spends the old one. AccessToken holds
// an exclusive lock on auth.lock from reading the tokens to saving their
// replacement, so concurrent Iona processes never spend the same one twice.
//
// If the refresh token can never work again, AccessToken deletes the stored
// tokens and returns an error wrapping ErrSignedOut. Any other failure, such
// as a network error, leaves the tokens in place for the next attempt.
func (s Store) AccessToken(ctx context.Context) (string, error) {
	return s.accessToken(ctx, tokenURL)
}

// accessToken is AccessToken with the token endpoint as a parameter, so
// tests can run it against a fake.
func (s Store) accessToken(ctx context.Context, tokenURL string) (string, error) {
	var access string
	err := s.withLock(ctx, func() error {
		// Read under the lock: another process may have refreshed while we waited.
		t, err := s.Tokens()
		if err != nil {
			return err
		}
		if time.Until(t.Expires) > refreshMargin {
			access = t.Access
			return nil
		}

		t, err = refresh(ctx, tokenURL, t)
		if unusable(err) {
			if rmErr := s.clearTokens(); rmErr != nil {
				return errors.Join(err, rmErr)
			}
			return fmt.Errorf("%w (%v)", ErrSignedOut, err)
		}
		if err != nil {
			return err
		}
		if err := s.saveTokens(t); err != nil {
			return err
		}
		access = t.Access
		return nil
	})
	return access, err
}

// refresh trades t's refresh token for a new set of tokens.
func refresh(ctx context.Context, tokenURL string, t Tokens) (Tokens, error) {
	tr, err := requestToken(ctx, tokenURL, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {t.ClientID},
		"refresh_token": {t.Refresh},
		"resource":      {resource},
		// No scope: leaving it out keeps the grant as it is.
	})
	if err != nil {
		return Tokens{}, err
	}
	return tr.tokens(t.ClientID, time.Now())
}

// unusable reports whether err means the stored tokens can never work again,
// so only a new sign-in helps. A refresh that lost plan usage counts: the old
// refresh token is already spent.
func unusable(err error) bool {
	var oe *oauthError
	return errors.As(err, &oe) && slices.Contains(signInAgain, oe.Code) || errors.Is(err, errNoPlanUsage)
}

// clearTokens deletes the stored tokens. The host ID stays.
func (s Store) clearTokens() error {
	err := os.Remove(filepath.Join(s.dir, "auth.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// lockPoll is how often withLock retries a lock another holder has.
const lockPoll = 50 * time.Millisecond

// withLock runs fn while holding an exclusive flock on auth.lock. The lock
// belongs to the open file, so it serializes goroutines and processes alike,
// and the OS releases it when the process exits, even after a crash.
//
// While another holder has the lock, withLock waits until ctx is done. A
// blocking flock could not see ctx, and the holder may be slow to finish
// (logout retries) or never finish (a suspended process).
func (s Store) withLock(ctx context.Context, fn func() error) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "auth.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close() // closing the file releases the lock
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("lock %s: %w", f.Name(), err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for %s: %w", f.Name(), ctx.Err())
		case <-time.After(lockPoll):
		}
	}
	return fn()
}
