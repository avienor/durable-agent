package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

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
// Telegram. They are delivered in order.
type progress struct {
	Conv    string `json:"conv"`    // empty before the first delivery
	Runs    int    `json:"runs"`    // ended runs whose outcome reached Telegram
	Pending bool   `json:"pending"` // a send of run Runs's outcome started, and whether it arrived is unknown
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
	s.rec = next
	return nil
}

// outcome is what the owner reads for an ended run.
func outcome(r durable.Run) string {
	switch msg, _ := r.Answer(); r.StopReason {
	case model.Stop:
		if text := msg.Text(); text != "" {
			return text
		}
		return "(empty answer)"
	case model.StopAborted:
		return "Stopped."
	default:
		return "Failed: " + r.Failure
	}
}

// sender is the only goroutine that sends to Telegram, and the only writer
// of the delivery progress.
type sender struct {
	api   *botAPI
	h     *durable.Harness
	state *stateFile
	chat  int64
	wake  <-chan struct{}
	log   io.Writer
}

// resentMarker starts a message that may already have reached the owner.
const resentMarker = "[resent] "

// run delivers outcomes at its start and after each wake, until stop is
// closed. A failed delivery is tried again after a growing wait. A send in
// flight when stop closes is let finish, so that its result is recorded
// and a restart does not send it again.
func (s *sender) run(stop <-chan struct{}) {
	backoff := time.Duration(0)
	for {
		if err := s.deliver(stop); err != nil {
			fmt.Fprintln(s.log, "telegram: deliver:", err)
			backoff = min(max(2*backoff, time.Second), time.Minute)
		} else {
			backoff = 0
		}
		var retry <-chan time.Time
		if backoff > 0 {
			retry = time.After(backoff)
		}
		select {
		case <-stop:
			return
		case <-s.wake:
		case <-retry:
		}
	}
}

// deliver sends the outcome of every ended run of the current conversation
// that has not reached Telegram, in order, and records each.
func (s *sender) deliver(stop <-chan struct{}) error {
	for {
		select {
		case <-stop:
			return nil
		default:
		}
		p, current := s.state.delivered(), s.state.current()
		if p.Conv != current {
			p = progress{Conv: current}
			if err := s.state.setDelivered(p); err != nil {
				return err
			}
		}
		if p.Conv == "" {
			return nil
		}
		id, err := durable.ParseID(p.Conv)
		if err != nil {
			return err
		}
		conv, err := s.h.Read(id)
		if errors.Is(err, durable.ErrNotFound) {
			return nil // no input stored yet
		}
		if err != nil {
			return err
		}
		if p.Runs >= len(conv.Runs) || conv.Runs[p.Runs].StopReason == "" {
			return nil
		}
		text := outcome(conv.Runs[p.Runs])
		if p.Pending {
			text = resentMarker + text
		}
		p.Pending = true
		if err := s.state.setDelivered(p); err != nil {
			return err
		}
		err = s.api.sendMessage(context.Background(), s.chat, text)
		if _, refused := errors.AsType[*apiError](err); refused {
			p.Pending = false // Telegram refused it, so it did not reach the owner
			if err := s.state.setDelivered(p); err != nil {
				return err
			}
		}
		if err != nil {
			return err
		}
		p.Runs, p.Pending = p.Runs+1, false
		if err := s.state.setDelivered(p); err != nil {
			return err
		}
	}
}
