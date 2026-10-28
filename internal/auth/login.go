package auth

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"uuid"
)

// Endpoints and fixed values of "Sign in with ChatGPT" for open-source apps:
// https://developers.openai.com/siwc/token-sharing-open-source/sign-in
const (
	authorizeURL = "https://auth.openai.com/api/accounts/authorize"
	tokenURL     = "https://auth.openai.com/api/accounts/oauth/token"
	revokeURL    = "https://auth.openai.com/api/accounts/oauth/revoke"

	// The docs require a loopback redirect on 127.0.0.1, never "localhost".
	callbackAddr = "127.0.0.1:1455"
	callbackPath = "/auth/callback"

	// registrationClientID asks OpenAI to register a new client for this user.
	// The callback returns the client ID it issued, which every later request uses.
	registrationClientID = "dynamic_agent_client"

	resource = "https://api.openai.com/v1"
	// directScope lets the tokens spend the user's ChatGPT plan on the Responses API.
	directScope = "chatgpt.tokens.use.direct"
	scope       = "openid profile email offline_access resource.invoke " + directScope
)

var errNoPlanUsage = errors.New("ChatGPT plan usage was not granted")

// Tokens is what a sign-in grants.
type Tokens struct {
	// ClientID is the client OpenAI issued at registration. Refreshing and
	// signing in again need it. Store keeps it in its own file, not in
	// auth.json, so it outlives the tokens.
	ClientID string    `json:"-"`
	Access   string    `json:"access_token"`
	Refresh  string    `json:"refresh_token"`
	IDToken  string    `json:"id_token"`
	Expires  time.Time `json:"expires"`
}

// NewHostID returns a new ext_agent_host_id, which identifies this installation
// to OpenAI. Generate it once, store it, and reuse it for every sign-in.
func NewHostID() string {
	return "urn:uuid:" + uuid.NewV4().String()
}

// LoginOptions configures Store.Login.
type LoginOptions struct {
	// AgentName is shown to the user on OpenAI's consent screen when a new
	// client is registered.
	AgentName string
	// OpenURL shows the user the authorization URL, for example by opening a browser.
	OpenURL func(url string)

	// Store.Login fills these in from the store.
	hostID string
	// clientID is the client issued at an earlier sign-in, which OpenAI asks
	// apps to reuse. Empty registers a new client.
	clientID string
}

// Login signs the user in with ChatGPT and stores the tokens. It waits for
// the browser to return to a local callback server, then exchanges the
// authorization code for tokens. It waits until the user finishes or ctx is
// cancelled.
//
// It reuses the stored client and registers a new one only when there is
// none. A newly issued client ID is stored even if the sign-in then fails,
// so the next attempt reuses it instead of registering yet another client.
func (s Store) Login(ctx context.Context, opts LoginOptions) error {
	return s.login(ctx, opts, callbackAddr, tokenURL)
}

// login is Login with the callback address and token endpoint as parameters,
// so tests can run it against fakes.
func (s Store) login(ctx context.Context, opts LoginOptions, addr, tokenURL string) error {
	var err error
	if opts.hostID, err = s.HostID(); err != nil {
		return err
	}
	if opts.clientID, err = s.ClientID(); err != nil {
		return err
	}

	issued, t, signInErr := signIn(ctx, opts, addr, tokenURL)
	// Store under the lock, so a refresh or logout in another process cannot
	// overwrite or delete what this sign-in stores.
	return s.withLock(ctx, func() error {
		if issued != "" && issued != opts.clientID {
			if err := s.write("client-id", []byte(issued+"\n")); err != nil {
				return errors.Join(signInErr, err)
			}
		}
		if signInErr != nil {
			return signInErr
		}
		return s.saveTokens(t)
	})
}

// signIn runs one browser sign-in. issued is the client it signed in with,
// known as soon as the callback arrives, so it is set even when exchanging
// the code fails afterwards.
func signIn(ctx context.Context, opts LoginOptions, addr, tokenURL string) (issued string, t Tokens, err error) {
	// Listen before the browser opens, so the callback has somewhere to land.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", Tokens{}, fmt.Errorf("listen for the sign-in callback (is another login running?): %w", err)
	}
	redirectURI := "http://" + ln.Addr().String() + callbackPath

	verifier := newVerifier()
	state := rand.Text()
	results := make(chan callbackResult, 1)
	srv := &http.Server{Handler: callbackHandler(state, opts.clientID, results)}
	go srv.Serve(ln)
	defer srv.Close()

	opts.OpenURL(authorizationURL(opts, redirectURI, state, challengeFor(verifier)))

	var res callbackResult
	select {
	case res = <-results:
	case <-ctx.Done():
		return "", Tokens{}, ctx.Err()
	}
	if res.err != nil {
		return "", Tokens{}, res.err
	}
	t, err = exchangeCode(ctx, tokenURL, res.clientID, res.code, verifier, redirectURI)
	return res.clientID, t, err
}

func authorizationURL(opts LoginOptions, redirectURI, state, challenge string) string {
	q := url.Values{
		"ext_agent_host_id":     {opts.hostID},
		"response_type":         {"code"},
		"redirect_uri":          {redirectURI},
		"scope":                 {scope},
		"resource":              {resource},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		// The nonce protects the ID token, which Iona does not use to identify
		// the user yet, but the docs ask for a fresh one on every attempt.
		"nonce": {rand.Text()},
	}
	if opts.clientID != "" {
		q.Set("client_id", opts.clientID)
	} else {
		q.Set("client_id", registrationClientID)
		q.Set("agent_name_hint", opts.AgentName)
	}
	return authorizeURL + "?" + q.Encode()
}

// callbackResult is what the browser brought back to the callback server.
type callbackResult struct {
	code     string
	clientID string
	err      error
}

// callbackHandler serves the redirect from OpenAI and sends the first result
// for this login attempt to results. clientID is the client the login
// reuses, or "" when it registers a new one.
func callbackHandler(state, clientID string, results chan<- callbackResult) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+callbackPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		// A different state belongs to another login attempt, or to someone
		// forging a callback. Reject it and keep waiting for ours.
		if q.Get("state") != state {
			http.Error(w, "This sign-in link is out of date. Start the login again.", http.StatusBadRequest)
			return
		}

		var res callbackResult
		switch {
		case q.Get("error") != "":
			res.err = fmt.Errorf("sign-in was not completed: %s", q.Get("error"))
		case q.Get("code") == "":
			res.err = errors.New("sign-in callback has no authorization code")
		case clientID == "" && q.Get("client_id") == "":
			res.err = errors.New("sign-in callback has no issued client ID, so registration did not complete")
		// Signing in again may leave client_id out, but must not switch clients.
		case clientID != "" && q.Get("client_id") != "" && q.Get("client_id") != clientID:
			res.err = fmt.Errorf("sign-in returned client %q, but Iona signed in with %q", q.Get("client_id"), clientID)
		default:
			res = callbackResult{code: q.Get("code"), clientID: cmp.Or(clientID, q.Get("client_id"))}
		}
		if res.err != nil {
			http.Error(w, res.err.Error(), http.StatusBadRequest)
		} else {
			fmt.Fprintln(w, "Signed in to Iona. You can close this window.")
		}

		select {
		case results <- res:
		default: // a result for this attempt was already sent
		}
	})
	return mux
}

func exchangeCode(ctx context.Context, tokenURL, clientID, code, verifier, redirectURI string) (Tokens, error) {
	tr, err := requestToken(ctx, tokenURL, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
		"resource":      {resource},
	})
	if err != nil {
		return Tokens{}, err
	}
	return tr.tokens(clientID, time.Now())
}

// tokenResponse is the token endpoint's JSON reply.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

// tokenClient bounds every token request. AccessToken holds the refresh lock
// while it waits, so a hung request would block every Iona process.
var tokenClient = &http.Client{Timeout: 30 * time.Second}

// oauthError is an error reply from the token endpoint, such as
// {"error": "invalid_grant"}.
type oauthError struct {
	Status      string `json:"-"`
	Code        string `json:"error"`
	Description string `json:"error_description"`
}

func (e *oauthError) Error() string {
	msg := fmt.Sprintf("token request failed (%s): %s", e.Status, e.Code)
	if e.Description != "" {
		msg += ": " + e.Description
	}
	return msg
}

func requestToken(ctx context.Context, tokenURL string, form url.Values) (tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := tokenClient.Do(req)
	if err != nil {
		return tokenResponse{}, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		oe := &oauthError{Status: resp.Status}
		// A reply without an OAuth error code, such as a proxy's HTML page,
		// is reported as it is.
		if json.Unmarshal(body, oe) != nil || oe.Code == "" {
			return tokenResponse{}, fmt.Errorf("token request failed (%s): %s", resp.Status, body)
		}
		return tokenResponse{}, oe
	}

	var tr tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return tokenResponse{}, fmt.Errorf("decode token response: %w", err)
	}
	return tr, nil
}

func (tr tokenResponse) tokens(clientID string, now time.Time) (Tokens, error) {
	if tr.AccessToken == "" || tr.RefreshToken == "" || tr.ExpiresIn <= 0 {
		return Tokens{}, errors.New("token response is missing access_token, refresh_token or expires_in")
	}
	// Signing in does not by itself grant plan usage; the user must allow it too.
	if !slices.Contains(strings.Fields(tr.Scope), directScope) {
		return Tokens{}, fmt.Errorf("%w (scope %q has no %s)", errNoPlanUsage, tr.Scope, directScope)
	}
	return Tokens{
		ClientID: clientID,
		Access:   tr.AccessToken,
		Refresh:  tr.RefreshToken,
		IDToken:  tr.IDToken,
		Expires:  now.Add(time.Duration(tr.ExpiresIn) * time.Second),
	}, nil
}
