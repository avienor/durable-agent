package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/avienor/iona/internal/durable"
	"github.com/avienor/iona/internal/model"
)

// record is the state file. The main goroutine writes Conversation and the
// sender writes Delivered; every write saves both.
type record struct {
	Conversation string   `json:"conversation"` // where the owner's messages go
	Delivered    progress `json:"delivered"`
}

// progress is how far the outcomes of a conversation's ended runs reached
// Telegram. They are delivered in order, each as one or more parts.
type progress struct {
	Conv    string `json:"conv"`              // empty before the first delivery
	Runs    int    `json:"runs"`              // ended runs whose outcome reached Telegram
	Parts   int    `json:"parts"`             // parts of run Runs's outcome that reached Telegram
	Pending bool   `json:"pending"`           // a send of part Parts started, and whether it arrived is unknown
	Refused string `json:"refused,omitempty"` // why Telegram refused part Parts for good; a note goes in its place
}

// stateFile is the record and the file that keeps it.
type stateFile struct {
	path string
	mu   sync.Mutex
	rec  record
}

// loadState reads path, or starts an empty record if it does not exist.
func loadState(path string) (*stateFile, error) {
	s := &stateFile{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &s.rec); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func (s *stateFile) current() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec.Conversation
}

func (s *stateFile) delivered() progress {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec.Delivered
}

func (s *stateFile) setCurrent(id string) error {
	return s.change(func(r *record) { r.Conversation = id })
}

func (s *stateFile) setDelivered(p progress) error {
	return s.change(func(r *record) { r.Delivered = p })
}

// change applies f and saves the record, unless f changed nothing. It
// writes a temporary file and renames it over the old one, so a crash
// leaves either the old record or the new one.
func (s *stateFile) change(f func(*record)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.rec
	f(&next)
	if next == s.rec {
		return nil
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), filepath.Base(s.path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // fails harmlessly once renamed
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(s.path)); err != nil { // makes the rename itself survive a power loss
		return err
	}
	s.rec = next
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// outcome is what the owner reads for an ended run, followed by the
// messages the run never took, so the owner can send them again.
func outcome(r durable.Run) string {
	var b strings.Builder
	switch r.StopReason {
	case model.Stop:
		var text string
		for _, turn := range r.Turns { // a turn that called tools has text too
			text = addTurn(text, turn.Attempts[len(turn.Attempts)-1].Answer.Text())
		}
		if text == "" {
			text = "(empty answer)" // Telegram refuses a blank message
		}
		b.WriteString(text)
	case model.StopAborted:
		b.WriteString("Stopped.")
	default:
		why, kind := r.Failed()
		b.WriteString("Failed: " + why)
		if kind == durable.FailureUsageLimit {
			b.WriteString("\nSee your usage at " + model.UsageURL)
		}
	}
	for _, in := range r.Dropped {
		b.WriteString("\n\nNot sent to the model: " + in.Text())
	}
	return b.String()
}

// addTurn adds a turn's text to the text of the turns before it, as the
// owner reads an answer that took several turns.
func addTurn(text, turn string) string {
	switch {
	case strings.TrimSpace(turn) == "":
		return text
	case text == "":
		return turn
	default:
		return text + "\n\n" + turn
	}
}

// sender is the only goroutine that sends to Telegram, and the only writer
// of the delivery progress.
type sender struct {
	api     *botAPI
	h       *durable.Harness
	state   *stateFile
	chat    int64
	live    *live
	pace    time.Duration // the least time between two sends
	log     io.Writer
	last    time.Time // when the last send started
	ends    int       // the live ends count the last delivery started from
	settled bool      // the last delivery finished, and no run ended since
	shown   int       // the live version the last draft showed
	draftID int64     // the last draft's draft_id
	draft   string    // the last draft's text
	draftAt time.Time // when the last draft was sent
}

// resentMarker starts a message that may already have reached the owner.
const resentMarker = "[resent] "

// partLimit is the most UTF-16 units of an outcome one message carries.
// Telegram takes 4096, and the rest is room for resentMarker, so that an
// outcome splits the same way whether or not a part is marked.
const partLimit = 4096 - len(resentMarker)

// run delivers outcomes, then shows the draft, at its start and after each
// wake, until ctx is done. A delivery reads the whole conversation, so it
// runs only at the start, after a run ended and after an error, and not
// for every piece of a draft. A failed delivery is tried again after a
// growing wait, or after the wait a 429 asks for. A send of an outcome in
// flight when ctx ends is let finish, so that its result is recorded and a
// restart does not send it again.
func (s *sender) run(ctx context.Context) {
	backoff := time.Duration(0)
	for {
		var err error
		if ends := s.live.ended(); ends != s.ends || !s.settled {
			s.ends = ends
			err = s.deliver(ctx)
			s.settled = err == nil
		}
		if err == nil {
			err = s.sendNotices(ctx)
		}
		if err == nil {
			err = s.showDraft(ctx)
		}
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			fmt.Fprintln(s.log, "telegram: deliver:", err)
			backoff = min(max(2*backoff, time.Second), time.Minute)
			if ae, ok := errors.AsType[*apiError](err); ok {
				backoff = max(backoff, ae.RetryAfter)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		default:
			backoff = 0
			select {
			case <-ctx.Done():
				return
			case <-s.live.wake:
			}
		}
	}
}

// paced waits until a send keeps pace, and reports false if ctx ended first.
func (s *sender) paced(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Until(s.last.Add(s.pace))):
		return true
	}
}

// draftRefresh is how often a draft that did not change is sent again.
// Telegram drops a draft about 30 seconds after its last update.
const draftRefresh = 15 * time.Second

// showDraft shows the answer so far of the run going on, if it changed
// since the last draft. An answer longer than one message shows only its
// first part, ending in "…", so the draft never starts over; that draft is
// sent again now and then while the answer goes on, so it does not fade. A
// draft that fails is skipped, unless Telegram asked for a wait.
func (s *sender) showDraft(ctx context.Context) error {
	if _, _, version := s.live.read(); version == s.shown || !s.paced(ctx) {
		return nil
	}
	text, id, version := s.live.read() // the newest, after the wait
	s.shown = version
	if text == "" {
		return nil
	}
	parts := split(text, partLimit)
	if len(parts) > 1 {
		parts[0] += "…"
	}
	if id == s.draftID && parts[0] == s.draft && time.Since(s.draftAt) < draftRefresh {
		return nil // frozen at the first part, and still showing
	}
	s.draftID, s.draft, s.draftAt = id, parts[0], time.Now()
	s.last = s.draftAt
	err := s.api.sendMessageDraft(ctx, s.chat, id, parts[0])
	if ae, ok := errors.AsType[*apiError](err); ok && ae.RetryAfter > 0 {
		return err
	}
	if err != nil && ctx.Err() == nil {
		fmt.Fprintln(s.log, "telegram: draft:", err)
	}
	return nil
}

// sendNotices sends the replies to commands. A notice that fails is
// dropped, unless Telegram asked for a wait.
func (s *sender) sendNotices(ctx context.Context) error {
	for _, text := range s.live.takeNotices() {
		if !s.paced(ctx) {
			return nil
		}
		s.last = time.Now()
		err := s.api.sendMessage(ctx, s.chat, text)
		if ae, ok := errors.AsType[*apiError](err); ok && ae.RetryAfter > 0 {
			return err
		}
		if err != nil && ctx.Err() == nil {
			fmt.Fprintln(s.log, "telegram: notice:", err)
		}
	}
	return nil
}

// deliver sends the outcome of every ended run that has not reached
// Telegram, in order and part by part, and records each part. It finishes
// the conversation it was delivering before it moves to the current one,
// so an answer of a conversation /new replaced still arrives.
func (s *sender) deliver(ctx context.Context) error {
	for {
		p, current := s.state.delivered(), s.state.current()
		if p.Conv == "" {
			p.Conv = current
		}
		if p.Conv == "" {
			return nil
		}
		id, err := durable.ParseID(p.Conv)
		if err != nil {
			return err
		}
		conv, err := s.h.Read(id)
		if err != nil && !errors.Is(err, durable.ErrNotFound) { // not found: no input stored yet
			return err
		}
		if p.Runs >= len(conv.Runs) || conv.Runs[p.Runs].StopReason == "" {
			if p.Conv == current {
				return nil
			}
			// The conversation is closed, so its runs are done.
			if err := s.state.setDelivered(progress{Conv: current}); err != nil {
				return err
			}
			continue
		}
		parts := split(outcome(conv.Runs[p.Runs]), partLimit)
		if p.Parts >= len(parts) { // the last part was given up on, or an older version split it into more
			p = progress{Conv: p.Conv, Runs: p.Runs + 1}
			if err := s.state.setDelivered(p); err != nil {
				return err
			}
			continue
		}
		text := parts[p.Parts]
		if p.Refused != "" {
			text = "(Telegram refused a message of this answer: " + p.Refused + ")"
		}
		if p.Pending {
			text = resentMarker + text
		}
		if !s.paced(ctx) {
			return nil
		}
		wasPending := p.Pending
		p.Pending = true
		if err := s.state.setDelivered(p); err != nil {
			return err
		}
		s.last = time.Now()
		err = s.api.sendMessage(context.WithoutCancel(ctx), s.chat, text)
		if ae, refused := errors.AsType[*apiError](err); refused {
			// A refused copy did not reach the owner, so whether an earlier
			// one did is as unknown as before.
			p.Pending = wasPending
			switch {
			case ae.Code != http.StatusBadRequest:
			case p.Refused == "":
				// Sending it again cannot help. A note takes its place, sent
				// as the part would have been.
				fmt.Fprintln(s.log, "telegram: deliver:", err)
				p.Refused, p.Pending = ae.Description, false
				err = nil
			default:
				fmt.Fprintln(s.log, "telegram: deliver: the note was refused too:", err)
				p.Parts, p.Pending, p.Refused = p.Parts+1, false, "" // give up on this part, so the rest still arrive
				err = nil
			}
			if err := s.state.setDelivered(p); err != nil {
				return err
			}
			if err == nil {
				continue
			}
		}
		if err != nil {
			return err
		}
		p.Parts, p.Pending, p.Refused = p.Parts+1, false, ""
		if p.Parts == len(parts) {
			p.Runs, p.Parts = p.Runs+1, 0
		}
		if err := s.state.setDelivered(p); err != nil {
			return err
		}
	}
}

// split cuts text into parts of at most limit UTF-16 units, the unit
// Telegram counts in. A part ends after its last newline when that keeps it
// over half the limit, and never inside a character.
func split(text string, limit int) []string {
	var parts []string
	for text != "" {
		units, end, newline := 0, len(text), -1
		for i, r := range text {
			n := utf16.RuneLen(r)
			if n < 0 {
				n = 1 // an invalid rune is sent as U+FFFD
			}
			if units+n > limit {
				end = i
				break
			}
			units += n
			if r == '\n' && units > limit/2 {
				newline = i + 1
			}
		}
		if end < len(text) && newline > 0 {
			end = newline
		}
		parts = append(parts, text[:end])
		text = text[end:]
	}
	return parts
}
