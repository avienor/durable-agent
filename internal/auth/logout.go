package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// revokeDelays are the pauses between revocation attempts. OpenAI asks apps
// to retry network failures and 5xx replies while the refresh token is still
// available, and after Logout deletes it there is no second chance.
var revokeDelays = []time.Duration{time.Second, 2 * time.Second}

// Logout revokes the sign-in at OpenAI and deletes the stored tokens. The
// client ID and host ID stay, so the next sign-in reuses them.
//
// If OpenAI does not confirm the revocation, Logout still deletes the tokens
// and returns an error saying so. If nobody is signed in, it returns an error
// wrapping ErrSignedOut.
func (s Store) Logout(ctx context.Context) error {
	return s.logout(ctx, revokeURL)
}

// logout is Logout with the revocation endpoint as a parameter, so tests can
// run it against a fake.
func (s Store) logout(ctx context.Context, revokeURL string) error {
	// Hold the lock so another process cannot refresh, and so store a new
	// refresh token, while this one is revoked.
	return s.withLock(ctx, func() error {
		t, err := s.Tokens()
		if errors.Is(err, ErrSignedOut) {
			// auth.json may still exist without its client, so clear it anyway.
			// If that fails, report only the failure: the caller must not
			// read "already signed out" while tokens are left on disk.
			if rmErr := s.clearTokens(); rmErr != nil {
				return rmErr
			}
			return err
		}
		if err != nil {
			return err
		}

		revokeErr := revoke(ctx, revokeURL, t)
		if err := s.clearTokens(); err != nil {
			return errors.Join(revokeErr, err)
		}
		if revokeErr != nil {
			return fmt.Errorf("signed out on this computer, but OpenAI did not confirm the sign-in was revoked (%w); "+
				"to be sure, disconnect Iona in ChatGPT settings", revokeErr)
		}
		return nil
	})
}

// revoke revokes t's refresh token, retrying temporary failures.
func revoke(ctx context.Context, revokeURL string, t Tokens) error {
	for attempt := 0; ; attempt++ {
		retry, err := revokeOnce(ctx, revokeURL, t)
		if !retry || attempt == len(revokeDelays) {
			return err
		}
		select {
		case <-time.After(revokeDelays[attempt]):
		case <-ctx.Done():
			return err
		}
	}
}

// revokeOnce sends one revocation request. retry reports whether the failure
// is temporary: a network error or a 5xx reply.
func revokeOnce(ctx context.Context, revokeURL string, t Tokens) (retry bool, err error) {
	form := url.Values{
		"token":           {t.Refresh},
		"token_type_hint": {"refresh_token"},
		"client_id":       {t.ClientID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, revokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := tokenClient.Do(req)
	if err != nil {
		return true, fmt.Errorf("revoke request: %w", err)
	}
	defer resp.Body.Close()
	// An empty 200 means revoked, even for a token that was already invalid.
	if resp.StatusCode == http.StatusOK {
		return false, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode >= 500, fmt.Errorf("revoke request failed (%s): %s", resp.Status, body)
}
