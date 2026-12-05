package chatgpt

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/avienor/durable-agent/model"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// The plan-usage docs forbid ChatGPT's own backend-api endpoints.
const baseURL = "https://api.openai.com/v1"

const UsageURL = "https://chatgpt.com/settings/usage"

const codeUsageLimit = "subscription_sharing_usage_limit_exceeded"

// Codex reads this code as a request that did not fit
// (codex-rs/codex-api/src/error.rs).
const codeContextOverflow = "context_length_exceeded"

// A reasoning model may send nothing while it thinks, so this is minutes,
// not seconds.
const streamIdle = 5 * time.Minute

var errSilent = errors.New("the server sent nothing")

// The window oh-my-pi assumes for a model whose listing names none.
const defaultContextWindow = 272_000

// Error is a failure the server reported, before or during the stream.
type Error struct {
	HTTPStatus int // 200 when the failure arrived mid-stream
	Code       string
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

func (e *Error) Is(target error) bool {
	usage := e.Code == codeUsageLimit
	switch target {
	case model.ErrUsageLimit:
		return usage
	case model.ErrBusy:
		return e.HTTPStatus >= 500 || e.HTTPStatus == http.StatusTooManyRequests && !usage
	case model.ErrContextOverflow:
		return e.Code == codeContextOverflow
	}
	return false
}

// Client calls the Responses API with the user's plan usage.
type Client struct {
	accessToken func(context.Context) (string, error)
	baseURL     string
	http        *http.Client
	idle        time.Duration

	mu     sync.Mutex
	models map[string]listing // by slug, once the model list has arrived
}

// New returns a client that asks accessToken for a bearer token before each
// request: an OAuth access token for the user's ChatGPT plan.
func New(accessToken func(context.Context) (string, error)) *Client {
	return newClient(accessToken, baseURL)
}

func newClient(accessToken func(context.Context) (string, error), baseURL string) *Client {
	// No client timeout: an answer can stream for minutes.
	return &Client{accessToken: accessToken, baseURL: baseURL, http: &http.Client{}, idle: streamIdle}
}

type listing struct {
	Slug          string `json:"slug"`
	Visibility    string `json:"visibility"`
	ContextWindow int    `json:"context_window"`
	Levels        []struct {
		Effort model.Effort `json:"effort"`
	} `json:"supported_reasoning_levels"`
}

func (c *Client) list(ctx context.Context) ([]listing, error) {
	resp, err := c.send(ctx, http.MethodGet, "/models", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var body struct {
		Models []listing `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("read model list: %w", err)
	}
	return body.Models, nil
}

// Models returns the slugs of the models the account may use, sorted.
func (c *Client) Models(ctx context.Context) ([]string, error) {
	list, err := c.list(ctx)
	if err != nil {
		return nil, err
	}
	var slugs []string
	for _, m := range list {
		// Other visibilities are models the account may not pick.
		if m.Visibility == "list" {
			slugs = append(slugs, m.Slug)
		}
	}
	slices.Sort(slugs)
	return slugs, nil
}

// ContextWindow returns how many tokens the model reads at once, from the
// model list.
func (c *Client) ContextWindow(ctx context.Context, slug string) (int, error) {
	m, err := c.model(ctx, slug)
	if err != nil {
		return 0, err
	}
	return cmp.Or(m.ContextWindow, defaultContextWindow), nil
}

// The model list offers ultra, but plan usage refuses it with HTTP 400
// invalid_value (seen on the live API). Its description promises task
// delegation, and the plan-usage docs reject multi_agent.
const effortUltra model.Effort = "ultra"

// Efforts returns the efforts the model takes, in the model list's order.
// A model that does not reason takes none.
func (c *Client) Efforts(ctx context.Context, slug string) ([]model.Effort, error) {
	m, err := c.model(ctx, slug)
	if err != nil {
		return nil, err
	}
	var efforts []model.Effort
	for _, l := range m.Levels {
		if l.Effort != effortUltra {
			efforts = append(efforts, l.Effort)
		}
	}
	return efforts, nil
}

// model asks for the model list once and keeps it.
func (c *Client) model(ctx context.Context, slug string) (listing, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.models == nil {
		list, err := c.list(ctx)
		if err != nil {
			return listing{}, err
		}
		c.models = make(map[string]listing, len(list))
		for _, m := range list {
			c.models[m.Slug] = m
		}
	}
	m, ok := c.models[slug]
	if !ok {
		return listing{}, fmt.Errorf("the model list has no model %q", slug)
	}
	return m, nil
}

// Turn sends one request and streams the answer. onText gets each delta on
// the calling goroutine as it arrives; if it returns an error, Turn stops.
// onText may be nil.
//
// Turn always returns the assistant message, with what arrived so far and a
// stop reason, even when err is not nil: err is nil exactly when the reason is
// Stop. A stream the server leaves silent for too long is broken. Turn
// never retries.
func (c *Client) Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error) {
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
		return a.message(model.Stop), nil
	case ctx.Err() != nil:
		return a.message(model.StopAborted), fmt.Errorf("answer aborted: %w", ctx.Err())
	case errors.Is(context.Cause(sctx), errSilent):
		return a.message(model.StopError), fmt.Errorf("%w: %w for %s", model.ErrBrokenStream, errSilent, c.idle)
	default:
		return a.message(model.StopError), err
	}
}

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
