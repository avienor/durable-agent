package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// baseURL is the public API. The plan-usage docs forbid ChatGPT's own
// backend-api endpoints.
const baseURL = "https://api.openai.com/v1"

// Request is what one turn sends. The client always sets store:false and
// stream:true and sends the whole history; neither is an option.
type Request struct {
	Model        string
	Instructions string
	Messages     []HistoryMessage // the whole history, read-only during Turn
	Tools        []ToolSpec       // the tools the model may call
}

// ToolSpec declares a tool to the model. Parameters is a JSON schema for
// the arguments in strict form: every property required, none added, and
// an optional one typed as nullable.
type ToolSpec struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// TextDelta is text that arrived for the assistant message: Part is its
// index in the returned Message.Content.
type TextDelta struct {
	Part int
	Text string
}

// ErrUsageLimit matches an *Error that means the user's plan usage ran out.
var ErrUsageLimit = errors.New("ChatGPT plan usage limit reached")

// UsageURL is where the user sees their ChatGPT plan usage.
const UsageURL = "https://chatgpt.com/settings/usage"

const codeUsageLimit = "subscription_sharing_usage_limit_exceeded"

// ErrBrokenStream matches a stream that broke, ended early, went silent or
// could not be parsed before the response ended. The server said nothing
// about why, so asking again may work. It never matches an error the server
// reported or one onText returned.
var ErrBrokenStream = errors.New("broken stream")

// streamIdle is how long Turn waits for the server to send anything, from
// the request on, before it calls the stream broken. A reasoning model may
// send nothing while it thinks, so this is minutes, not seconds.
const streamIdle = 5 * time.Minute

var errSilent = errors.New("the server sent nothing")

// Error is a failure the server reported, before or during the stream.
type Error struct {
	HTTPStatus int    // 200 when the failure arrived mid-stream
	Code       string // e.g. subscription_sharing_usage_limit_exceeded
	Message    string
	Param      string
	RequestID  string
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("model request failed")
	if e.HTTPStatus != http.StatusOK {
		fmt.Fprintf(&b, " with HTTP %d", e.HTTPStatus)
	}
	if e.Code != "" {
		fmt.Fprintf(&b, ": %s", e.Code)
	}
	if e.Message != "" {
		fmt.Fprintf(&b, ": %s", e.Message)
	}
	if e.Param != "" {
		fmt.Fprintf(&b, " (param %s)", e.Param)
	}
	if e.RequestID != "" {
		fmt.Fprintf(&b, " (request ID %s)", e.RequestID)
	}
	return b.String()
}

// Is reports whether target is ErrUsageLimit and e means it.
func (e *Error) Is(target error) bool {
	return target == ErrUsageLimit && e.Code == codeUsageLimit
}

// Client calls the Responses API with the user's plan usage.
type Client struct {
	accessToken func(context.Context) (string, error)
	baseURL     string
	http        *http.Client
	idle        time.Duration // streamIdle, shorter in tests
}

// New returns a client that asks accessToken for a bearer token before each
// request. Pass auth.Store.AccessToken: model does not import auth.
func New(accessToken func(context.Context) (string, error)) *Client {
	return newClient(accessToken, baseURL)
}

// newClient is New with the base URL as a parameter, so tests can run it
// against a fake server.
func newClient(accessToken func(context.Context) (string, error), baseURL string) *Client {
	// No client timeout: an answer can stream for minutes. The caller's ctx
	// bounds every request instead, and Turn gives up on a silent stream.
	return &Client{accessToken: accessToken, baseURL: baseURL, http: &http.Client{}, idle: streamIdle}
}

// Models returns the slugs of the models the account may use, sorted.
func (c *Client) Models(ctx context.Context) ([]string, error) {
	resp, err := c.send(ctx, http.MethodGet, "/models", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var body struct {
		Models []struct {
			Slug       string `json:"slug"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("read model list: %w", err)
	}
	var slugs []string
	for _, m := range body.Models {
		// Other visibilities are models the account may not pick.
		if m.Visibility == "list" {
			slugs = append(slugs, m.Slug)
		}
	}
	slices.Sort(slugs)
	return slugs, nil
}

// Turn sends one request and streams the answer. onText gets each delta on
// the calling goroutine as it arrives; if it returns an error, Turn stops.
// onText may be nil.
//
// Turn always returns the assistant message, with what arrived so far and a
// stop reason, even when err is not nil: err is nil exactly when the reason is
// Stop. Once the stream has ended, a later cancellation does not change the
// result. A stream the server leaves silent for too long is broken. Turn
// never retries.
func (c *Client) Turn(ctx context.Context, req Request, onText func(TextDelta) error) (Message, error) {
	a := answer{model: req.Model}
	sctx, stall := context.WithCancelCause(ctx)
	defer stall(nil)
	watchdog := time.AfterFunc(c.idle, func() { stall(errSilent) })
	defer watchdog.Stop()
	err := func() error {
		body, err := encodeRequest(req)
		if err != nil {
			return err
		}
		resp, err := c.send(sctx, http.MethodPost, "/responses", body)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		resp.Body = heartbeat{resp.Body, watchdog, c.idle}
		return a.read(sctx, resp, onText)
	}()

	switch {
	case err == nil:
		return a.message(Stop), nil
	case ctx.Err() != nil:
		// However the failure showed itself (a refused token lock, a read
		// error on a closed body), the cause was the cancel.
		return a.message(StopAborted), fmt.Errorf("answer aborted: %w", ctx.Err())
	case errors.Is(context.Cause(sctx), errSilent):
		return a.message(StopError), fmt.Errorf("%w: %w for %s", ErrBrokenStream, errSilent, c.idle)
	default:
		return a.message(StopError), err
	}
}

// heartbeat is a response body that pushes the watchdog back by idle
// whenever bytes arrive.
type heartbeat struct {
	io.ReadCloser
	watchdog *time.Timer
	idle     time.Duration
}

func (h heartbeat) Read(p []byte) (int, error) {
	n, err := h.ReadCloser.Read(p)
	if n > 0 {
		h.watchdog.Reset(h.idle)
	}
	return n, err
}

// send makes one request with a fresh bearer token. A status other than 2xx
// becomes an *Error.
func (c *Client) send(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	token, err := c.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, refused(resp)
	}
	return resp, nil
}
