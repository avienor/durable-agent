package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/avienor/iona/internal/durable"
)

// pollSeconds is how long a getUpdates waits for an update. Telegram allows
// up to 50.
const pollSeconds = 50

// botAPI is the Bot API calls Iona makes, over plain net/http. Its base URL
// holds the token, so no error it returns includes a URL.
type botAPI struct {
	base string
	poll *http.Client // longer than a long poll
	send *http.Client
}

func newBotAPI(apiURL, token string) *botAPI {
	if apiURL == "" {
		apiURL = "https://api.telegram.org"
	}
	return &botAPI{
		base: apiURL + "/bot" + token,
		poll: &http.Client{Timeout: (pollSeconds + 15) * time.Second},
		send: &http.Client{Timeout: 30 * time.Second},
	}
}

// apiError is Telegram answering ok:false. The request reached Telegram and
// was refused, so nothing was delivered. Any other error from a call, such
// as a timeout, leaves unknown whether Telegram acted on it.
type apiError struct {
	Method      string
	Code        int
	Description string
	RetryAfter  time.Duration // from parameters.retry_after, with code 429
}

func (e *apiError) Error() string {
	return fmt.Sprintf("telegram %s: %d %s", e.Method, e.Code, e.Description)
}

// fatal reports whether retrying cannot help: the token is wrong, or
// another poller or a webhook holds the bot.
func (e *apiError) fatal() bool {
	return e.Code == http.StatusUnauthorized || e.Code == http.StatusNotFound || e.Code == http.StatusConflict
}

// call posts req as JSON to method and decodes the result into result.
func (b *botAPI) call(ctx context.Context, client *http.Client, method string, req, result any) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, b.base+"/"+method, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("telegram %s: bad request", method) // its error would hold the URL
	}
	hr.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(hr)
	if err != nil {
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return fmt.Errorf("telegram %s: %w", method, err)
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return fmt.Errorf("telegram %s: HTTP %d: %w", method, resp.StatusCode, err)
	}
	if !r.OK {
		code := r.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return &apiError{Method: method, Code: code, Description: r.Description, RetryAfter: time.Duration(r.Parameters.RetryAfter) * time.Second}
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(r.Result, result)
}

// next long-polls for the one update at or after offset. Asking with an
// offset confirms every update below it. ok is false when the poll ended
// with nothing.
func (b *botAPI) next(ctx context.Context, offset int64) (u wireUpdate, ok bool, err error) {
	var us []wireUpdate
	err = b.call(ctx, b.poll, "getUpdates", map[string]any{
		"offset":          offset,
		"limit":           1,
		"timeout":         pollSeconds,
		"allowed_updates": []string{"message"},
	}, &us)
	if err != nil || len(us) == 0 {
		return wireUpdate{}, false, err
	}
	return us[0], true, nil
}

// sendMessage sends text as plain text, without parse_mode: the model's
// markdown would make a parse mode refuse the whole message.
func (b *botAPI) sendMessage(ctx context.Context, chat int64, text string) error {
	return b.call(ctx, b.send, "sendMessage", map[string]any{"chat_id": chat, "text": text}, nil)
}

// sendMessageDraft shows text in the owner's chat as a message being
// written. Each call with the same draft id replaces the one before, and
// the draft fades unless a message replaces it.
func (b *botAPI) sendMessageDraft(ctx context.Context, chat, draftID int64, text string) error {
	return b.call(ctx, b.send, "sendMessageDraft", map[string]any{"chat_id": chat, "draft_id": draftID, "text": text}, nil)
}

type wireUpdate struct {
	UpdateID int64        `json:"update_id"`
	Message  *wireMessage `json:"message"`
}

type wireMessage struct {
	MessageID int64 `json:"message_id"`
	From      *struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	} `json:"from"`
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
	Text string `json:"text"`
}

// action is what one update asks of the frontend.
type action struct {
	kind  actionKind
	input durable.Input // actSend
	who   string        // actIgnore: who wrote, for the log
}

type actionKind int

const (
	actIgnore actionKind = iota // not the owner's private chat, or not a message
	actSend                     // the owner's text
	actStart                    // /start, which Telegram sends when the owner opens the chat
	actStop                     // /stop: end the run going on
	actNew                      // /new: start a new conversation
)

// commands are the owner's commands. Any other text, a slash or not, goes
// to the conversation.
var commands = map[string]actionKind{"/start": actStart, "/stop": actStop, "/new": actNew}

// classify turns an update into an action. It is the only place that checks
// the sender, so nothing from anyone but the owner reaches a conversation.
func classify(u wireUpdate, owner int64) action {
	m := u.Message
	if m == nil || m.From == nil {
		return action{kind: actIgnore, who: "an update with no sender"}
	}
	if owner == 0 || m.From.ID != owner || m.Chat.Type != "private" {
		who := fmt.Sprintf("user %d", m.From.ID)
		if m.From.Username != "" {
			who += " (@" + m.From.Username + ")"
		}
		return action{kind: actIgnore, who: who}
	}
	if strings.TrimSpace(m.Text) == "" {
		return action{kind: actIgnore, who: "the owner, a message with no text"}
	}
	// A command is the whole message, perhaps addressed to a bot, as in
	// "/stop@IonaBot" from a menu. Text after it makes it a message.
	text := strings.TrimSpace(m.Text)
	if strings.IndexFunc(text, unicode.IsSpace) < 0 {
		cmd, bot, at := strings.Cut(text, "@")
		if kind, ok := commands[cmd]; ok && (!at || bot != "") {
			return action{kind: kind}
		}
	}
	return action{kind: actSend, input: durable.Input{
		Text: m.Text,
		Key:  fmt.Sprintf("tg:%d:%d", m.Chat.ID, m.MessageID),
	}}
}
