package auth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const grantedReply = `{"access_token":"at","refresh_token":"rt","id_token":"it","token_type":"Bearer",` +
	`"expires_in":3600,"scope":"openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"}`

// tokenServer fakes OpenAI's token endpoint. It answers every request with
// reply and sends the form it received to the returned channel.
func tokenServer(t *testing.T, reply string) (*httptest.Server, <-chan url.Values) {
	forms := make(chan url.Values, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		forms <- r.PostForm
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv, forms
}

// query returns the query of the authorization URL Login opened.
func query(t *testing.T, rawURL string) url.Values {
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

// callback plays the browser coming back to Iona after sign-in, and returns
// the status code Iona answered with.
func callback(t *testing.T, redirectURI string, params url.Values) int {
	resp, err := http.Get(redirectURI + "?" + params.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// approve plays a user who signs in and allows plan usage.
func approve(t *testing.T, authURL string) {
	q := query(t, authURL)
	callback(t, q.Get("redirect_uri"), url.Values{
		"state": {q.Get("state")}, "code": {"the-code"}, "client_id": {"oaiapp_test"},
	})
}

func TestLogin(t *testing.T) {
	srv, forms := tokenServer(t, grantedReply)
	var auth url.Values
	opts := LoginOptions{
		HostID:    NewHostID(),
		AgentName: "Iona",
		OpenURL: func(rawURL string) {
			auth = query(t, rawURL)
			wrong := url.Values{"state": {"someone-else"}, "code": {"x"}, "client_id": {"x"}}
			if got := callback(t, auth.Get("redirect_uri"), wrong); got != http.StatusBadRequest {
				t.Errorf("callback with the wrong state answered %d, want %d", got, http.StatusBadRequest)
			}
			approve(t, rawURL)
		},
	}

	tokens, err := login(t.Context(), opts, "127.0.0.1:0", srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	for key, want := range map[string]string{
		"client_id":             registrationClientID,
		"agent_name_hint":       "Iona",
		"ext_agent_host_id":     opts.HostID,
		"scope":                 scope,
		"resource":              resource,
		"code_challenge_method": "S256",
	} {
		if got := auth.Get(key); got != want {
			t.Errorf("authorization URL %s = %q, want %q", key, got, want)
		}
	}

	form := <-forms
	for key, want := range map[string]string{
		"grant_type":   "authorization_code",
		"client_id":    "oaiapp_test",
		"code":         "the-code",
		"redirect_uri": auth.Get("redirect_uri"),
		"resource":     resource,
	} {
		if got := form.Get(key); got != want {
			t.Errorf("token request %s = %q, want %q", key, got, want)
		}
	}
	if challengeFor(form.Get("code_verifier")) != auth.Get("code_challenge") {
		t.Error("code_verifier in the token request does not match code_challenge")
	}

	if left := time.Until(tokens.Expires); left < 59*time.Minute || left > time.Hour {
		t.Errorf("tokens expire in %v, want about an hour", left)
	}
	tokens.Expires = time.Time{}
	want := Tokens{ClientID: "oaiapp_test", Access: "at", Refresh: "rt", IDToken: "it"}
	if tokens != want {
		t.Errorf("login() = %+v, want %+v", tokens, want)
	}
}

func TestLoginDenied(t *testing.T) {
	opts := LoginOptions{
		HostID: NewHostID(),
		OpenURL: func(rawURL string) {
			q := query(t, rawURL)
			callback(t, q.Get("redirect_uri"), url.Values{"state": {q.Get("state")}, "error": {"access_denied"}})
		},
	}
	// No token server: a denied sign-in must not reach the token endpoint.
	_, err := login(t.Context(), opts, "127.0.0.1:0", "http://127.0.0.1:1/unreachable")
	if err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Errorf("login() error = %v, want access_denied", err)
	}
}

func TestLoginWithoutPlanUsage(t *testing.T) {
	srv, _ := tokenServer(t, strings.Replace(grantedReply, " chatgpt.tokens.use.direct", "", 1))
	opts := LoginOptions{HostID: NewHostID(), OpenURL: func(rawURL string) { approve(t, rawURL) }}

	_, err := login(t.Context(), opts, "127.0.0.1:0", srv.URL)
	if err == nil || !strings.Contains(err.Error(), directScope) {
		t.Errorf("login() error = %v, want one about %s", err, directScope)
	}
}

func TestLoginAgain(t *testing.T) {
	srv, forms := tokenServer(t, grantedReply)
	var auth url.Values
	opts := LoginOptions{
		HostID:    NewHostID(),
		ClientID:  "oaiapp_saved",
		AgentName: "Iona",
		OpenURL: func(rawURL string) {
			auth = query(t, rawURL)
			// Signing in again, the callback may leave client_id out.
			callback(t, auth.Get("redirect_uri"), url.Values{"state": {auth.Get("state")}, "code": {"the-code"}})
		},
	}

	tokens, err := login(t.Context(), opts, "127.0.0.1:0", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := auth.Get("client_id"); got != "oaiapp_saved" {
		t.Errorf("authorization URL client_id = %q, want the saved client", got)
	}
	if auth.Has("agent_name_hint") {
		t.Error("authorization URL has agent_name_hint, which OpenAI wants only at registration")
	}
	if got := (<-forms).Get("client_id"); got != "oaiapp_saved" {
		t.Errorf("token request client_id = %q, want the saved client", got)
	}
	if tokens.ClientID != "oaiapp_saved" {
		t.Errorf("tokens.ClientID = %q, want the saved client", tokens.ClientID)
	}
}

func TestLoginAgainRejectsAnotherClient(t *testing.T) {
	opts := LoginOptions{
		HostID:   NewHostID(),
		ClientID: "oaiapp_saved",
		OpenURL: func(rawURL string) {
			q := query(t, rawURL)
			callback(t, q.Get("redirect_uri"), url.Values{
				"state": {q.Get("state")}, "code": {"the-code"}, "client_id": {"oaiapp_other"},
			})
		},
	}
	_, err := login(t.Context(), opts, "127.0.0.1:0", "http://127.0.0.1:1/unreachable")
	if err == nil || !strings.Contains(err.Error(), "oaiapp_other") {
		t.Errorf("login() error = %v, want one about the other client", err)
	}
}
