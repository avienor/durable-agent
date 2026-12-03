package chatgpt

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/avienor/iona/model"
	"io"
	"iter"
	"net/http"
	"strings"
)

// event is one Responses stream event. Only the fields Iona reads are
// listed; which ones are set depends on Type.
type event struct {
	Type        string        `json:"type"`
	OutputIndex int           `json:"output_index"`
	Delta       string        `json:"delta"`
	Item        *outputItem   `json:"item"`
	Response    *wireResponse `json:"response"`

	// Set on "error" events.
	Code    string `json:"code"`
	Message string `json:"message"`
	Param   string `json:"param"`
}

type outputItem struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Phase string `json:"phase"`

	// Set on function_call items.
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`

	// Set on message items.
	Content []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
}

// text returns the item's text: its output_text and refusal parts joined.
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
}

// answer builds the assistant message from the stream as it arrives, so the
// text received so far is there whenever the stream stops.
type answer struct {
	model    string // the slug the request asked for
	parts    []*outPart
	byOutput map[int]*outPart // the provider's output_index -> its part
}

// outPart is one part of the message being built: text, or a tool call once
// its output item is done.
type outPart struct {
	index  int // in the message's Content
	text   strings.Builder
	opaque string
	call   *model.ToolCall // set for a tool call, which has no text
}

func (a *answer) message(reason model.StopReason) model.Message {
	m := model.Message{Role: model.RoleAssistant, StopReason: reason, Model: a.model}
	for _, p := range a.parts {
		if p.call != nil {
			m.Content = append(m.Content, *p.call)
			continue
		}
		m.Content = append(m.Content, model.Text{Text: p.text.String(), Opaque: p.opaque})
	}
	return m
}

// part returns the part for the provider's output index, adding it on first
// use. Iona numbers parts by their place in the message: output items it
// does not keep, such as reasoning, take no number. A tool call takes its
// number when its item is done, so a call the stream cut off leaves no gap
// before the parts that follow.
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

// add appends text to the part and then hands it to onText: the message
// already holds a delta when onText sees it, so a failing onText loses
// nothing that it was shown.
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

// read applies the stream's events until the response ends. It returns nil
// only after response.completed.
func (a *answer) read(ctx context.Context, resp *http.Response, onText func(model.TextDelta) error) error {
	requestID := requestID(resp.Header)
	for data, err := range events(resp.Body) {
		if err != nil {
			return fmt.Errorf("%w: %w", model.ErrBrokenStream, err)
		}
		// Stop at once on cancel: the body may hold more buffered events,
		// and onText must not see any of them.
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

// apply handles one event. done reports that the response has ended; err is
// nil only when it completed.
func (a *answer) apply(ev event, requestID string, onText func(model.TextDelta) error) (done bool, err error) {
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
			// Only a whole call becomes a part: its arguments are useless
			// until they are complete.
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
	// Other events (created, in_progress, *.done snapshots) repeat what Iona
	// already has.
	return false, nil
}

// finish completes a part from its output item: the item's full text, and
// the ID and phase OpenAI needs when the text is sent back. Text the deltas
// missed still reaches onText. Text that contradicts the deltas is an
// error, since onText (and in M3, storage) has already seen the deltas.
func (a *answer) finish(p *outPart, item outputItem, onText func(model.TextDelta) error) error {
	p.opaque = encodeOpaque(item.ID, item.Phase)
	full, have := item.text(), p.text.String()
	if !strings.HasPrefix(full, have) {
		return fmt.Errorf("output item %s: its text does not match the streamed deltas", item.ID)
	}
	return a.add(p, full[len(have):], onText)
}

// events yields the data of each server-sent event in r. An event's data
// lines are joined with newlines; other fields and comments are skipped. An
// event cut off by the end of r is dropped.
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
