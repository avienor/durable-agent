package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// signedIn returns a store holding tokens that expire after left.
func signedIn(t *testing.T, left time.Duration) Store {
	s := registered(t, "oaiapp_test")
	err := s.saveTokens(Tokens{
		ClientID: "oaiapp_test", Access: "old-at", Refresh: "old-rt", IDToken: "old-it",
		Expires: time.Now().Add(left),
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// replyServer fakes the token endpoint answering every request with status
// and body.
func replyServer(t *testing.T, status int, body string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAccessTokenStillValid(t *testing.T) {
	s := signedIn(t, time.Hour)
	// Nothing listens here: a valid token must not reach the token endpoint.
	got, err := s.accessToken(t.Context(), "http://127.0.0.1:1/unreachable")
	if err != nil || got != "old-at" {
		t.Errorf("accessToken() = %q, %v; want old-at", got, err)
	}
}

func TestAccessTokenRefreshes(t *testing.T) {
	s := signedIn(t, time.Minute)
	srv, forms := tokenServer(t, grantedReply)

	got, err := s.accessToken(t.Context(), srv.URL)
	if err != nil || got != "at" {
		t.Fatalf("accessToken() = %q, %v; want at", got, err)
	}

	form := <-forms
	for key, want := range map[string]string{
		"grant_type":    "refresh_token",
		"client_id":     "oaiapp_test",
		"refresh_token": "old-rt",
		"resource":      resource,
		"scope":         "",
	} {
		if got := form.Get(key); got != want {
			t.Errorf("refresh request %s = %q, want %q", key, got, want)
		}
	}

	// The rotated refresh token must be saved, or the next refresh reuses a spent one.
	stored, err := s.Tokens()
	if err != nil {
		t.Fatal(err)
	}
	if stored.Refresh != "rt" || stored.ClientID != "oaiapp_test" || time.Until(stored.Expires) < 59*time.Minute {
		t.Errorf("stored tokens = %+v, want the refreshed ones", stored)
	}
}

func TestAccessTokenSignsOut(t *testing.T) {
	for name, srv := range map[string]*httptest.Server{
		"invalid_grant":        replyServer(t, http.StatusBadRequest, `{"error":"invalid_grant"}`),
		"refresh_token_reused": replyServer(t, http.StatusBadRequest, `{"error":"refresh_token_reused"}`),
		"plan usage lost": replyServer(t, http.StatusOK,
			strings.Replace(grantedReply, " chatgpt.tokens.use.direct", "", 1)),
	} {
		t.Run(name, func(t *testing.T) {
			s := signedIn(t, time.Minute)
			if _, err := s.accessToken(t.Context(), srv.URL); !errors.Is(err, ErrSignedOut) {
				t.Errorf("accessToken() error = %v, want ErrSignedOut", err)
			}
			if _, err := s.Tokens(); !errors.Is(err, ErrSignedOut) {
				t.Errorf("after an unusable refresh, Tokens() error = %v, want ErrSignedOut", err)
			}
		})
	}
}

func TestAccessTokenKeepsTokensOnTemporaryFailure(t *testing.T) {
	for name, url := range map[string]string{
		"server error":  replyServer(t, http.StatusServiceUnavailable, `<html>down</html>`).URL,
		"network error": "http://127.0.0.1:1/unreachable",
	} {
		t.Run(name, func(t *testing.T) {
			s := signedIn(t, time.Minute)
			_, err := s.accessToken(t.Context(), url)
			if err == nil || errors.Is(err, ErrSignedOut) {
				t.Errorf("accessToken() error = %v, want a temporary failure", err)
			}
			if stored, err := s.Tokens(); err != nil || stored.Refresh != "old-rt" {
				t.Errorf("after a temporary failure, Tokens() = %+v, %v; want the old tokens", stored, err)
			}
		})
	}
}

func TestAccessTokenRefreshesOnce(t *testing.T) {
	s := signedIn(t, time.Minute)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		time.Sleep(50 * time.Millisecond) // give the other callers time to pile up
		io.WriteString(w, grantedReply)
	}))
	t.Cleanup(srv.Close)

	// Separate Store values open the lock file separately, as separate processes would.
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if got, err := NewStore(s.dir).accessToken(t.Context(), srv.URL); err != nil || got != "at" {
				t.Errorf("accessToken() = %q, %v; want at", got, err)
			}
		})
	}
	wg.Wait()
	if n := requests.Load(); n != 1 {
		t.Errorf("token endpoint got %d refresh requests, want 1", n)
	}
}

func TestAccessTokenStopsWaitingForTheLock(t *testing.T) {
	s := signedIn(t, time.Hour)
	// Another process holds the lock and does not let go, as a suspended one would.
	held, release := make(chan struct{}), make(chan struct{})
	go NewStore(s.dir).withLock(context.Background(), func() error {
		close(held)
		<-release
		return nil
	})
	<-held
	defer close(release)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := s.accessToken(ctx, "http://127.0.0.1:1/unreachable"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("accessToken() error = %v, want it to stop waiting when ctx is done", err)
	}
}
