package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// revokeServer fakes the revocation endpoint. It answers the requests in
// order with statuses, repeating the last one, and counts them.
func revokeServer(t *testing.T, statuses ...int) (*httptest.Server, *atomic.Int32, <-chan url.Values) {
	var requests atomic.Int32
	forms := make(chan url.Values, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		forms <- r.PostForm
		n := int(requests.Add(1))
		w.WriteHeader(statuses[min(n, len(statuses))-1])
	}))
	t.Cleanup(srv.Close)
	return srv, &requests, forms
}

func fastRetries(t *testing.T) {
	old := revokeDelays
	revokeDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { revokeDelays = old })
}

func TestLogout(t *testing.T) {
	s := signedIn(t, time.Hour)
	hostID, err := s.HostID()
	if err != nil {
		t.Fatal(err)
	}
	srv, _, forms := revokeServer(t, http.StatusOK)

	if err := s.logout(t.Context(), srv.URL); err != nil {
		t.Fatal(err)
	}

	form := <-forms
	for key, want := range map[string]string{
		"token":           "old-rt",
		"token_type_hint": "refresh_token",
		"client_id":       "oaiapp_test",
	} {
		if got := form.Get(key); got != want {
			t.Errorf("revoke request %s = %q, want %q", key, got, want)
		}
	}
	if _, err := s.Tokens(); !errors.Is(err, ErrSignedOut) {
		t.Errorf("after logout, Tokens() error = %v, want ErrSignedOut", err)
	}
	// The next sign-in reuses the client and the host.
	if got, err := s.ClientID(); err != nil || got != "oaiapp_test" {
		t.Errorf("after logout, ClientID() = %q, %v; want oaiapp_test", got, err)
	}
	if got, err := s.HostID(); err != nil || got != hostID {
		t.Errorf("after logout, HostID() = %q, %v; want %q", got, err, hostID)
	}
}

func TestLogoutRetriesTemporaryFailures(t *testing.T) {
	fastRetries(t)
	s := signedIn(t, time.Hour)
	srv, requests, _ := revokeServer(t, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusOK)

	if err := s.logout(t.Context(), srv.URL); err != nil {
		t.Errorf("logout() error = %v, want the third attempt to succeed", err)
	}
	if n := requests.Load(); n != 3 {
		t.Errorf("revoke endpoint got %d requests, want 3", n)
	}
}

func TestLogoutUnconfirmed(t *testing.T) {
	fastRetries(t)
	for name, tc := range map[string]struct {
		status   int
		attempts int32
	}{
		"server keeps failing": {http.StatusServiceUnavailable, 3},
		"client error":         {http.StatusBadRequest, 1}, // retrying would not help
	} {
		t.Run(name, func(t *testing.T) {
			s := signedIn(t, time.Hour)
			srv, requests, _ := revokeServer(t, tc.status)

			err := s.logout(t.Context(), srv.URL)
			if err == nil || errors.Is(err, ErrSignedOut) || !strings.Contains(err.Error(), "ChatGPT settings") {
				t.Errorf("logout() error = %v, want one telling the user to disconnect Iona", err)
			}
			if n := requests.Load(); n != tc.attempts {
				t.Errorf("revoke endpoint got %d requests, want %d", n, tc.attempts)
			}
			// The tokens are deleted even though OpenAI did not confirm.
			if _, err := s.Tokens(); !errors.Is(err, ErrSignedOut) {
				t.Errorf("after logout, Tokens() error = %v, want ErrSignedOut", err)
			}
		})
	}
}

func TestLogoutSignedOut(t *testing.T) {
	err := NewStore(t.TempDir()).logout(t.Context(), "http://127.0.0.1:1/unreachable")
	if !errors.Is(err, ErrSignedOut) {
		t.Errorf("logout() error = %v, want ErrSignedOut", err)
	}
}

func TestLogoutReportsFailedCleanup(t *testing.T) {
	// auth.json without its client-id, in a directory where it cannot be deleted.
	s := NewStore(t.TempDir())
	if err := s.saveTokens(Tokens{Refresh: "rt"}); err != nil {
		t.Fatal(err)
	}
	if err := s.withLock(t.Context(), func() error { return nil }); err != nil { // creates auth.lock
		t.Fatal(err)
	}
	if err := os.Chmod(s.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(s.dir, 0o700) })

	err := s.logout(t.Context(), "http://127.0.0.1:1/unreachable")
	if err == nil || errors.Is(err, ErrSignedOut) {
		t.Errorf("logout() error = %v, want the failed deletion, not ErrSignedOut", err)
	}
}
