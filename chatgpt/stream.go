package chatgpt

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/avienor/durable-agent/model"
	"io"
	"iter"
	"net/http"
	"strings"
)

type event struct {
	Type        string        `json:"type"`
	OutputIndex int           `json:"output_index"`
	Delta       string        `json:"delta"`
	Item        *outputItem   `json:"item"`
	Response    *wireResponse `json:"response"`

	Code    string `json:"code"`
	Message string `json:"message"`
	Param   string `json:"param"`
}

type outputItem struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Phase string `json:"phase"`

	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`

	Content []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
}

func (it outputItem) text() string {
	var b strings.Builder
	for _, c := range it.Content {
		b.WriteString(c.Text)
		b.WriteString(c.Refusal)
	}
	return b.String()
}

type wireResponse struct {
	Error             *wireError `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage *struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

type answer struct {
	model    string
	parts    []*outPart
	byOutput map[int]*outPart
	usage    model.Usage
}

type outPart struct {
	index  int
	text   strings.Builder
	opaque string
	call   *model.ToolCall
}

func (a *answer) message(reason model.StopReason) model.Message {
	m := model.Message{Role: model.RoleAssistant, StopReason: reason, Model: a.model, Usage: a.usage}
	for _, p := range a.parts {
		if p.call != nil {
			m.Content = append(m.Content, *p.call)
			continue
		}
		m.Content = append(m.Content, model.Text{Text: p.text.String(), Opaque: p.opaque})
	}
	return m
}

func (a *answer) part(output int) *outPart {
	if p, ok := a.byOutput[output]; ok {
		return p
	}
	if a.byOutput == nil {
		a.byOutput = map[int]*outPart{}
	}
	p := &outPart{index: len(a.parts)}
	a.parts = append(a.parts, p)
	a.byOutput[output] = p
	return p
}

func (a *answer) add(p *outPart, text string, onText func(model.TextDelta) error) error {
	if text == "" {
		return nil
	}
	p.text.WriteString(text)
	if onText == nil {
		return nil
	}
	if err := onText(model.TextDelta{Part: p.index, Text: text}); err != nil {
		return fmt.Errorf("deliver text: %w", err)
	}
	return nil
}

// read returns nil only after response.completed.
func (a *answer) read(ctx context.Context, resp *http.Response, onText func(model.TextDelta) error) error {
	requestID := requestID(resp.Header)
	for data, err := range events(resp.Body) {
		if err != nil {
			return fmt.Errorf("%w: %w", model.ErrBrokenStream, err)
		}
		// Stop at once on cancel: the body may hold more buffered events.
		if err := ctx.Err(); err != nil {
			return err
		}
		var ev event
		if err := json.Unmarshal(data, &ev); err != nil {
			return fmt.Errorf("%w: decode stream event: %w", model.ErrBrokenStream, err)
		}
		done, err := a.apply(ev, requestID, onText)
		if done || err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: it ended before the answer was complete (request ID %s): %w", model.ErrBrokenStream, requestID, io.ErrUnexpectedEOF)
}

func (a *answer) apply(ev event, requestID string, onText func(model.TextDelta) error) (done bool, err error) {
	if ev.Response != nil && ev.Response.Usage != nil {
		a.usage = model.Usage{Input: ev.Response.Usage.InputTokens, Output: ev.Response.Usage.OutputTokens}
	}
	switch ev.Type {
	case "response.output_item.added":
		if ev.Item != nil && ev.Item.Type == "message" {
			a.part(ev.OutputIndex)
		}
	case "response.output_text.delta", "response.refusal.delta":
		return false, a.add(a.part(ev.OutputIndex), ev.Delta, onText)
	case "response.output_item.done":
		switch {
		case ev.Item == nil:
		case ev.Item.Type == "message":
			return false, a.finish(a.part(ev.OutputIndex), *ev.Item, onText)
		case ev.Item.Type == "function_call":
			it := ev.Item
			a.part(ev.OutputIndex).call = &model.ToolCall{
				ID: it.CallID, Name: it.Name, Arguments: it.Arguments, Opaque: encodeOpaque(it.ID, ""),
			}
		}
	case "response.completed":
		return true, nil
	case "response.incomplete":
		reason := "no reason given"
		if ev.Response != nil && ev.Response.IncompleteDetails != nil {
			reason = ev.Response.IncompleteDetails.Reason
		}
		return true, &Error{HTTPStatus: http.StatusOK, Message: "answer is incomplete: " + reason, RequestID: requestID}
	case "response.failed":
		e := &Error{HTTPStatus: http.StatusOK, Message: "response failed", RequestID: requestID}
		if ev.Response != nil && ev.Response.Error != nil {
			e.Code, e.Message, e.Param = ev.Response.Error.Code, ev.Response.Error.Message, ev.Response.Error.Param
		}
		return true, e
	case "error":
		return true, &Error{HTTPStatus: http.StatusOK, Code: ev.Code, Message: ev.Message, Param: ev.Param, RequestID: requestID}
	}
	return false, nil
}

// finish completes a part from its output item: the item's full text, and
// the ID and phase OpenAI needs when the text is sent back.
func (a *answer) finish(p *outPart, item outputItem, onText func(model.TextDelta) error) error {
	p.opaque = encodeOpaque(item.ID, item.Phase)
	full, have := item.text(), p.text.String()
	if !strings.HasPrefix(full, have) {
		return fmt.Errorf("output item %s: its text does not match the streamed deltas", item.ID)
	}
	return a.add(p, full[len(have):], onText)
}

// An event's data lines are joined with newlines. An event cut off by the
// end of r is dropped.
func events(r io.Reader) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64<<10), 16<<20) // an event can hold a whole response
		var data []byte
		for sc.Scan() {
			line := sc.Bytes()
			if len(line) == 0 {
				if len(data) > 0 && !yield(data, nil) {
					return
				}
				data = nil
				continue
			}
			if rest, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				if data != nil {
					data = append(data, '\n')
				}
				data = append(data, bytes.TrimPrefix(rest, []byte(" "))...)
			}
		}
		if err := sc.Err(); err != nil {
			yield(nil, fmt.Errorf("read stream: %w", err))
		}
	}
}
