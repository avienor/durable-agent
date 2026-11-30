package durable

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/avienor/iona/internal/model"
	"github.com/avienor/iona/internal/tool"
)

// This file reads and writes runs. Each function that changes state is one
// commit, so a crash leaves a state that load and next understand.

type run struct {
	id      int64
	ordinal int
	model   string
}

// inputState is where a user input stands: waiting for the end of the run's
// tool round, joined to the run's history, or dropped because the run ended
// without an answer before it could join.
type inputState string

const (
	inputWaiting inputState = "waiting"
	inputJoined  inputState = "joined"
	inputDropped inputState = "dropped"
)

type input struct {
	id    int64
	text  string
	key   string
	sent  time.Time
	state inputState
	after int // the attempt it joined after; 0 when it joined before the first turn
}

// message returns in as the user message the model is sent.
func (in input) message() model.Message {
	msg := model.UserText(in.text)
	msg.Sent = in.sent
	return msg
}

// stored returns in as Read gives it to a frontend.
func (in input) stored() Input {
	return Input{Text: in.text, Key: in.key, Sent: in.sent}
}

type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// each runs query and calls scan for each row. It reads every row before it
// returns, because the database has one connection and open rows hold it:
// scan must not query.
func each(q querier, scan func(*sql.Rows) error, query string, args ...any) error {
	rows, err := q.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// exists returns an error matching ErrNotFound if no conversation has id.
func exists(q querier, id ID) error {
	err := q.QueryRow(`SELECT 1 FROM conversations WHERE id = ?`, id.s).Scan(new(int))
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w %s", ErrNotFound, id)
	}
	return err
}

// accept stores in as the user's next input to conversation id, in one
// commit, and returns the run it belongs to. While a run is unfinished, the
// input waits on it. Otherwise it starts a new run, which asks the model
// slug, joined before the run's first turn. accept stores the conversation
// too if it is new. If the conversation already holds an input with in's
// key, accept stores nothing and returns that input and its run.
func (h *Harness) accept(id ID, in Input, slug string) (run, InputID, error) {
	tx, err := h.db.Begin()
	if err != nil {
		return run{}, InputID{}, err
	}
	defer tx.Rollback()

	if in.Key != "" {
		r, stored, found, err := keyed(tx, id, in.Key)
		if err != nil || found {
			return r, stored, err
		}
	}
	now := h.now()
	sent := in.Sent
	if sent.IsZero() {
		sent = now
	}
	_, err = tx.Exec(`INSERT INTO conversations (id, created_ms) VALUES (?, ?) ON CONFLICT DO NOTHING`, id.s, now.UnixMilli())
	if err != nil {
		return run{}, InputID{}, err
	}
	r, found, err := openRun(tx, id)
	if err != nil {
		return run{}, InputID{}, err
	}
	state := inputWaiting
	if !found {
		if err := h.adoptDir(tx, id); err != nil {
			return run{}, InputID{}, err
		}
		if r, err = h.startRun(tx, id, slug); err != nil {
			return run{}, InputID{}, err
		}
		state = inputJoined
	}
	var stored InputID
	err = tx.QueryRow(`INSERT INTO inputs (run_id, text, state, key, sent_ms) VALUES (?, ?, ?, NULLIF(?, ''), ?) RETURNING id`,
		r.id, in.Text, state, in.Key, sent.UnixMilli()).Scan(&stored.n)
	if err != nil {
		return run{}, InputID{}, err
	}
	return r, stored, tx.Commit()
}

func keyed(q querier, id ID, key string) (r run, in InputID, found bool, err error) {
	err = q.QueryRow(`SELECT runs.id, runs.ordinal, runs.model, inputs.id FROM inputs JOIN runs ON runs.id = inputs.run_id
		WHERE runs.conversation_id = ? AND inputs.key = ?`, id.s, key).
		Scan(&r.id, &r.ordinal, &r.model, &in.n)
	if errors.Is(err, sql.ErrNoRows) {
		return run{}, InputID{}, false, nil
	}
	return r, in, err == nil, err
}

// startRun stores a new run of conversation id, which asks the model slug,
// with its first attempt started.
func (h *Harness) startRun(tx *sql.Tx, id ID, slug string) (run, error) {
	r := run{model: slug}
	err := tx.QueryRow(`SELECT COALESCE(MAX(ordinal), 0) + 1 FROM runs WHERE conversation_id = ?`, id.s).Scan(&r.ordinal)
	if err != nil {
		return run{}, err
	}
	err = tx.QueryRow(`INSERT INTO runs (conversation_id, ordinal, model) VALUES (?, ?, ?) RETURNING id`,
		id.s, r.ordinal, r.model).Scan(&r.id)
	if err != nil {
		return run{}, err
	}
	if _, err := tx.Exec(`INSERT INTO run_control (run_id, max_turns) VALUES (?, ?)`, r.id, h.cfg.MaxTurns); err != nil {
		return run{}, err
	}
	if _, err := tx.Exec(`INSERT INTO attempts (run_id, number, started_ms) VALUES (?, 1, ?)`, r.id, h.now().UnixMilli()); err != nil {
		return run{}, err
	}
	return r, nil
}

// waitingInputs returns the inputs waiting on r, read in tx, in the order
// they were sent.
func waitingInputs(tx *sql.Tx, r run) ([]input, error) {
	var list []input
	err := each(tx, func(rows *sql.Rows) error {
		in := input{state: inputWaiting}
		if err := rows.Scan(&in.id, &in.text); err != nil {
			return err
		}
		list = append(list, in)
		return nil
	}, `SELECT id, text FROM inputs WHERE run_id = ? AND state = 'waiting' ORDER BY id`, r.id)
	return list, err
}

// settleInputs settles the inputs still waiting on r, which ends in tx, and
// returns them as they were before, so the caller can report each one as
// queued that its frontend has not heard of. When r ends with an answer
// they start the next run, joined before its first turn, so no input is
// left behind an answer. That run asks next, the model the conversation is
// open with, which may not be the one r asked. When r ends without an
// answer, or the user stopped it, they are dropped (ADR-0007). The abort
// mark is read in tx, since Abort may commit it after the run's goroutine
// last read the run.
func (h *Harness) settleInputs(tx *sql.Tx, r run, answered bool, next string) ([]input, error) {
	waiting, err := waitingInputs(tx, r)
	if err != nil || len(waiting) == 0 {
		return nil, err
	}
	aborting, err := abortRequested(tx, r)
	if err != nil {
		return nil, err
	}
	if !answered || aborting {
		_, err := tx.Exec(`UPDATE inputs SET state = 'dropped' WHERE run_id = ? AND state = 'waiting'`, r.id)
		return waiting, err
	}
	var conv string
	if err := tx.QueryRow(`SELECT conversation_id FROM runs WHERE id = ?`, r.id).Scan(&conv); err != nil {
		return nil, err
	}
	successor, err := h.startRun(tx, ID{conv}, next)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(`UPDATE inputs SET run_id = ?, state = 'joined' WHERE run_id = ? AND state = 'waiting'`, successor.id, r.id)
	return waiting, err
}

// lastModel returns the model the conversation's last run asked.
func (h *Harness) lastModel(id ID) (string, error) {
	var slug string
	err := h.db.QueryRow(`SELECT model FROM runs WHERE conversation_id = ? ORDER BY ordinal DESC LIMIT 1`, id.s).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("conversation %s has no run to take a model from", id)
	}
	return slug, err
}

// adoptDir gives conversation id the harness's directory if it has none.
func (h *Harness) adoptDir(q querier, id ID) error {
	if h.cfg.Dir == "" {
		return nil
	}
	_, err := q.Exec(`INSERT INTO workdirs (conversation_id, dir) VALUES (?, ?) ON CONFLICT DO NOTHING`, id.s, h.cfg.Dir)
	return err
}

// workdir returns the directory conversation id's tools run in, or "" for
// the process's own.
func workdir(q querier, id ID) (string, error) {
	var dir string
	err := q.QueryRow(`SELECT dir FROM workdirs WHERE conversation_id = ?`, id.s).Scan(&dir)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return dir, err
}

func (h *Harness) openRun(id ID) (run, bool, error) {
	return openRun(h.db, id)
}

func openRun(q querier, id ID) (r run, found bool, err error) {
	err = q.QueryRow(`SELECT id, ordinal, model FROM runs WHERE conversation_id = ? AND ended_ms IS NULL`, id.s).
		Scan(&r.id, &r.ordinal, &r.model)
	if errors.Is(err, sql.ErrNoRows) {
		return run{}, false, nil
	}
	return r, err == nil, err
}

// appendDelta commits one delta of attempt n. A single statement outside a
// transaction is a commit of its own.
func (h *Harness) appendDelta(r run, n, seq int, d model.TextDelta) error {
	_, err := h.db.Exec(`INSERT INTO deltas (run_id, attempt_no, seq, part_no, text) VALUES (?, ?, ?, ?, ?)`,
		r.id, n, seq, d.Part, d.Text)
	if err != nil {
		return fmt.Errorf("store text: %w", err)
	}
	return nil
}

// startAttempt commits the start of attempt n of r, a retry in the same
// turn.
func (h *Harness) startAttempt(r run, n int) error {
	_, err := h.db.Exec(`INSERT INTO attempts (run_id, number, started_ms) VALUES (?, ?, ?)`, r.id, n, h.now().UnixMilli())
	return err
}

// startTurn commits the start of attempt n of r, the first of a new turn,
// with every input waiting on r joined after attempt n-1, whose tool results
// they follow, and returns those inputs as they waited. An input Send
// commits at the same moment either joins here or waits for the next turn:
// the two commits do not overlap. If the user has stopped r since its
// goroutine last read it, startTurn commits nothing, and the next step
// finishes the abort, dropping the inputs.
func (h *Harness) startTurn(r run, n int) ([]input, error) {
	tx, err := h.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if aborting, err := abortRequested(tx, r); err != nil || aborting {
		return nil, err
	}
	joined, err := waitingInputs(tx, r)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(`UPDATE inputs SET state = 'joined', after_attempt = ? WHERE run_id = ? AND state = 'waiting'`, n-1, r.id)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO attempts (run_id, number, started_ms) VALUES (?, ?, ?)`, r.id, n, h.now().UnixMilli()); err != nil {
		return nil, err
	}
	return joined, tx.Commit()
}

// endAttempt records how attempt n ended in one commit, with its tool calls,
// and reports whether the run ended with it. With a nonzero retryAt another
// attempt follows; a message that stopped with tool calls goes on to run
// them. Otherwise the run ends, and its waiting inputs are settled in the
// same commit and returned; a run they start asks the model next. Calls of
// a message that did not stop never run, even when another attempt
// follows, so they get results saying so at once: a run can still end with
// this attempt, and every call in history needs a result. Only msg's opaque
// data and calls are stored: its text is already in deltas, and text that
// never reached deltas was never shown.
func (h *Harness) endAttempt(r run, n int, msg model.Message, failure error, retryAt time.Time, next string) (ended bool, settled []input, err error) {
	now := h.now().UnixMilli()
	var why, kind sql.NullString
	if failure != nil {
		why = sql.NullString{String: failure.Error(), Valid: true}
		kind.String, kind.Valid = failureKinds[failureKind(failure)]
	}
	var at sql.NullInt64
	if !retryAt.IsZero() {
		at = sql.NullInt64{Int64: retryAt.UnixMilli(), Valid: true}
	}
	ended = !at.Valid && (msg.StopReason != model.Stop || len(msg.ToolCalls()) == 0)

	tx, err := h.db.Begin()
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback()

	for i, p := range msg.Content {
		switch p := p.(type) {
		case model.Text:
			if p.Opaque == "" {
				continue
			}
			_, err := tx.Exec(`INSERT INTO parts (run_id, attempt_no, part_no, opaque) VALUES (?, ?, ?, ?)`, r.id, n, i, p.Opaque)
			if err != nil {
				return false, nil, err
			}
		case model.ToolCall:
			var result sql.NullString
			var isError sql.NullInt64
			if msg.StopReason != model.Stop {
				res := tool.Result(p, tool.Output{}, errCallNotRun)
				result, isError = sql.NullString{String: res.Text, Valid: true}, sql.NullInt64{Int64: 1, Valid: true}
			}
			_, err := tx.Exec(`
				INSERT INTO tool_calls (run_id, attempt_no, part_no, call_id, name, arguments, opaque, result, is_error)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				r.id, n, i, p.ID, p.Name, p.Arguments, p.Opaque, result, isError)
			if err != nil {
				return false, nil, err
			}
		}
	}
	_, err = tx.Exec(`UPDATE attempts SET ended_ms = ?, stop_reason = ?, failure = ?, failure_kind = ?, retry_at_ms = ? WHERE run_id = ? AND number = ?`,
		now, msg.StopReason, why, kind, at, r.id, n)
	if err != nil {
		return false, nil, err
	}
	if ended {
		if _, err := tx.Exec(`UPDATE runs SET ended_ms = ?, stop_reason = ? WHERE id = ?`, now, msg.StopReason, r.id); err != nil {
			return false, nil, err
		}
		if settled, err = h.settleInputs(tx, r, failure == nil, next); err != nil {
			return false, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, nil, fmt.Errorf("store the end of the answer: %w", err)
	}
	return ended, settled, nil
}

// endRun ends r between attempts or after its tool calls, with failure as
// the reason when no attempt gives one. Its waiting inputs are dropped and
// returned.
func (h *Harness) endRun(r run, reason model.StopReason, failure string) ([]input, error) {
	tx, err := h.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE runs SET ended_ms = ?, stop_reason = ? WHERE id = ?`, h.now().UnixMilli(), reason, r.id); err != nil {
		return nil, err
	}
	if failure != "" {
		if _, err := tx.Exec(`UPDATE run_control SET failure = ? WHERE run_id = ?`, failure, r.id); err != nil {
			return nil, err
		}
	}
	settled, err := h.settleInputs(tx, r, false, "")
	if err != nil {
		return nil, err
	}
	return settled, tx.Commit()
}

func abortRequested(q querier, r run) (bool, error) {
	var aborting bool
	err := q.QueryRow(`SELECT abort_requested_ms IS NOT NULL FROM run_control WHERE run_id = ?`, r.id).Scan(&aborting)
	return aborting, err
}

// requestAbort commits the mark that the user stopped r. Committing it again
// keeps the first time.
func (h *Harness) requestAbort(r run) error {
	_, err := h.db.Exec(`UPDATE run_control SET abort_requested_ms = ? WHERE run_id = ? AND abort_requested_ms IS NULL`,
		h.now().UnixMilli(), r.id)
	return err
}

// abortOpenRun commits the mark that the user stopped conversation id's
// unfinished run, and returns the run's ID, or 0 when no run is unfinished.
// One statement picks the run and marks it, so an answer that ends one run
// and starts the next cannot commit in between.
func (h *Harness) abortOpenRun(id ID) (int64, error) {
	var run int64
	err := h.db.QueryRow(`
		UPDATE run_control SET abort_requested_ms = COALESCE(abort_requested_ms, ?)
		WHERE run_id = (SELECT id FROM runs WHERE conversation_id = ? AND ended_ms IS NULL)
		RETURNING run_id`, h.now().UnixMilli(), id.s).Scan(&run)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return run, err
}

// startToolRuns commits the intent of every job in one commit: a new run of
// each call, with its tool's declarations now.
func (h *Harness) startToolRuns(r run, attempt int, jobs []*job) error {
	now := h.now().UnixMilli()
	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, j := range jobs {
		_, err := tx.Exec(`
			INSERT INTO tool_runs (run_id, attempt_no, part_no, number, replay, keep, started_ms)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			r.id, attempt, j.part, j.number, j.tool.Replay.String(), keepName(j.tool.Keep), now)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store the tool calls' intent: %w", err)
	}
	return nil
}

// storeOutputs commits the output of every job that has new output, in one
// commit.
func (h *Harness) storeOutputs(r run, attempt int, jobs []*job) error {
	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var stored []*job
	for _, j := range jobs {
		if !j.dirty {
			continue
		}
		o := j.buf.Output()
		_, err := tx.Exec(`
			UPDATE tool_runs SET output = ?, dropped_lines = ?, dropped_bytes = ?
			WHERE run_id = ? AND attempt_no = ? AND part_no = ? AND number = ?`,
			o.Text, o.DroppedLines, o.DroppedBytes, r.id, attempt, j.part, j.number)
		if err != nil {
			return err
		}
		stored = append(stored, j)
	}
	if len(stored) == 0 {
		return nil
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store tool output: %w", err)
	}
	for _, j := range stored {
		j.dirty = false
	}
	return nil
}

// endToolRun commits a job's last output and its result in one commit.
func (h *Harness) endToolRun(r run, attempt int, j *job, res model.ToolResultMessage) error {
	o := j.buf.Output()
	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
		UPDATE tool_runs SET output = ?, dropped_lines = ?, dropped_bytes = ?, ended_ms = ?, ending = 'returned'
		WHERE run_id = ? AND attempt_no = ? AND part_no = ? AND number = ?`,
		o.Text, o.DroppedLines, o.DroppedBytes, h.now().UnixMilli(), r.id, attempt, j.part, j.number)
	if err != nil {
		return err
	}
	if err := setResult(tx, r, attempt, j.part, res); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store a tool result: %w", err)
	}
	return nil
}

// storeResult commits the result of a call that never ran.
func (h *Harness) storeResult(r run, attempt, part int, res model.ToolResultMessage) error {
	return setResult(h.db, r, attempt, part, res)
}

func setResult(q querier, r run, attempt, part int, res model.ToolResultMessage) error {
	_, err := q.Exec(`UPDATE tool_calls SET result = ?, is_error = ? WHERE run_id = ? AND attempt_no = ? AND part_no = ?`,
		res.Text, res.IsError, r.id, attempt, part)
	return err
}

// finishAbort ends r, which the user stopped, in one commit: each call of
// its last attempt without a result gets an aborted result holding the
// output stored for it, the run ends as aborted, and its waiting inputs are
// dropped. It returns those results and inputs.
func (h *Harness) finishAbort(r run) ([]model.ToolResultMessage, []input, error) {
	s, err := load(h.db, r)
	if err != nil {
		return nil, nil, err
	}
	now := h.now().UnixMilli()
	tx, err := h.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	var results []model.ToolResultMessage
	last := s.attempts[len(s.attempts)-1]
	for _, c := range last.calls {
		if c.result != nil {
			continue
		}
		var out tool.Output
		if tr, ok := c.lastRun(); ok {
			out = tr.out
			if !tr.ended {
				_, err := tx.Exec(`
					UPDATE tool_runs SET ended_ms = ?, ending = 'aborted'
					WHERE run_id = ? AND attempt_no = ? AND part_no = ? AND number = ?`,
					now, r.id, last.n, c.part, tr.number)
				if err != nil {
					return nil, nil, err
				}
			}
		}
		res := tool.Result(c.call, out, errCallAborted)
		if err := setResult(tx, r, last.n, c.part, res); err != nil {
			return nil, nil, err
		}
		results = append(results, res)
	}
	if _, err := tx.Exec(`UPDATE runs SET ended_ms = ?, stop_reason = 'aborted' WHERE id = ?`, now, r.id); err != nil {
		return nil, nil, err
	}
	settled, err := h.settleInputs(tx, r, false, "")
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("store the end of an aborted run: %w", err)
	}
	return results, settled, nil
}

// recover settles what a crash or a Close left open in r, in one commit, so
// that next can go on from it, and gives f the results it gave cut-off
// calls. It returns the event that ends r when it gives up on the run, after
// giving f the inputs that waited on it. The caller holds the
// conversation's lock, so no process is running r.
//
// A cut-off attempt fails as interrupted and counts toward the attempt
// limit, as in M3. A cut-off tool run ends as crashed. Its call runs again
// only when the tool was replay-safe when the run started and still is now;
// otherwise it gets an interrupted result with the output stored before the
// crash. A call cut off maxAttempts times gets an error result instead.
func (h *Harness) recover(r run, f *frontend) (Event, error) {
	s, err := load(h.db, r)
	if err != nil {
		return nil, err
	}
	if s.aborting {
		return nil, nil // finishAbort settles it, cut-off calls included
	}
	i := len(s.attempts) - 1
	last := s.attempts[i]
	if !last.ended {
		_, nth := s.position(i)
		msg := model.Message{Role: model.RoleAssistant, Model: r.model, StopReason: model.StopError}
		at, retry := h.retryAt(nth, msg, errInterrupted)
		_, settled, err := h.endAttempt(r, last.n, msg, errInterrupted, at, "")
		if err != nil {
			return nil, err
		}
		if err := f.queue(settled); err != nil {
			return nil, err
		}
		if !retry {
			return failed(fmt.Errorf("gave up after %d attempts: %w", nth, errInterrupted)), nil
		}
		return nil, nil
	}

	now := h.now().UnixMilli()
	tx, err := h.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var results []model.ToolResultMessage
	for _, c := range last.calls {
		// A call with a run and no result was cut off: in this run, or in
		// one an earlier recover marked crashed and let run again before
		// the next crash. Either way it is decided here, with the tools of
		// this code.
		tr, ok := c.lastRun()
		if c.result != nil || !ok {
			continue
		}
		if !tr.ended {
			_, err := tx.Exec(`
				UPDATE tool_runs SET ended_ms = ?, ending = 'crashed'
				WHERE run_id = ? AND attempt_no = ? AND part_no = ? AND number = ?`,
				now, r.id, last.n, c.part, tr.number)
			if err != nil {
				return nil, err
			}
		}
		crashes := 1
		for _, earlier := range c.runs[:len(c.runs)-1] {
			if earlier.ending == "crashed" {
				crashes++
			}
		}
		current, have := h.tools[c.call.Name]
		var failure error
		switch {
		case crashes >= maxAttempts:
			failure = fmt.Errorf("not run again: Iona stopped during this call %d times", crashes)
		case tr.replay == tool.Safe && have && current.Replay == tool.Safe:
			continue // it runs again
		default:
			failure = errCallInterrupted
		}
		res := tool.Result(c.call, tr.out, failure)
		if err := setResult(tx, r, last.n, c.part, res); err != nil {
			return nil, err
		}
		results = append(results, res)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, res := range results {
		if err := f.emit(CallEnded{Result: res}); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func load(q querier, r run) (runState, error) {
	s := runState{run: r}
	err := q.QueryRow(`SELECT max_turns, abort_requested_ms IS NOT NULL FROM run_control WHERE run_id = ?`, r.id).
		Scan(&s.maxTurns, &s.aborting)
	if err != nil {
		return runState{}, fmt.Errorf("read run %d: %w", r.ordinal, err)
	}

	byNumber := map[int]int{} // attempt number -> index in s.attempts
	err = each(q, func(rows *sql.Rows) error {
		var a attemptState
		var reason, failure, kind sql.NullString
		var retryAt sql.NullInt64
		if err := rows.Scan(&a.n, &a.ended, &reason, &failure, &kind, &retryAt); err != nil {
			return err
		}
		a.reason, a.failure = model.StopReason(reason.String), failure.String
		for k, name := range failureKinds {
			if kind.String == name {
				a.kind = k
			}
		}
		if retryAt.Valid {
			a.retryAt = time.UnixMilli(retryAt.Int64)
		}
		byNumber[a.n] = len(s.attempts)
		s.attempts = append(s.attempts, a)
		return nil
	}, `SELECT number, ended_ms IS NOT NULL, stop_reason, failure, failure_kind, retry_at_ms FROM attempts WHERE run_id = ? ORDER BY number`, r.id)
	if err != nil {
		return runState{}, err
	}

	err = each(q, func(rows *sql.Rows) error {
		var n int
		var c callState
		var result sql.NullString
		var isError sql.NullBool
		if err := rows.Scan(&n, &c.part, &c.call.ID, &c.call.Name, &c.call.Arguments, &c.call.Opaque, &result, &isError); err != nil {
			return err
		}
		if result.Valid {
			c.result = &model.ToolResultMessage{CallID: c.call.ID, Name: c.call.Name, Text: result.String, IsError: isError.Bool}
		}
		a := &s.attempts[byNumber[n]]
		a.calls = append(a.calls, c)
		return nil
	}, `SELECT attempt_no, part_no, call_id, name, arguments, opaque, result, is_error
		FROM tool_calls WHERE run_id = ? ORDER BY attempt_no, part_no`, r.id)
	if err != nil {
		return runState{}, err
	}

	err = each(q, func(rows *sql.Rows) error {
		var n, part int
		var tr toolRun
		var replay, keep string
		var ending sql.NullString
		if err := rows.Scan(&n, &part, &tr.number, &replay, &keep, &tr.ended, &ending, &tr.out.Text, &tr.out.DroppedLines, &tr.out.DroppedBytes); err != nil {
			return err
		}
		tr.ending = ending.String
		if replay == "safe" {
			tr.replay = tool.Safe
		}
		if keep == "tail" {
			tr.out.Keep = tool.Tail
		}
		a := &s.attempts[byNumber[n]]
		for i := range a.calls {
			if a.calls[i].part == part {
				a.calls[i].runs = append(a.calls[i].runs, tr)
			}
		}
		return nil
	}, `SELECT attempt_no, part_no, number, replay, keep, ended_ms IS NOT NULL, ending, output, dropped_lines, dropped_bytes
		FROM tool_runs WHERE run_id = ? ORDER BY attempt_no, part_no, number`, r.id)
	if err != nil {
		return runState{}, err
	}
	return s, nil
}

func keepName(k tool.Keep) string {
	if k == tool.Tail {
		return "tail"
	}
	return "head"
}

// storedRun is a run as history and Read list them.
type storedRun struct {
	run
	reason  model.StopReason // empty while unfinished
	failure string
}

// runs returns the runs of conversation id that w picks, up to ordinal
// through, in order.
func runs(q querier, id ID, w Window, through int) ([]storedRun, error) {
	last := w.Last
	if last == 0 {
		last = -1 // SQLite's LIMIT for no limit
	}
	var list []storedRun
	err := each(q, func(rows *sql.Rows) error {
		var s storedRun
		var reason, failure sql.NullString
		if err := rows.Scan(&s.id, &s.ordinal, &s.model, &reason, &failure); err != nil {
			return err
		}
		s.reason, s.failure = model.StopReason(reason.String), failure.String
		list = append(list, s)
		return nil
	}, `SELECT * FROM (SELECT r.id, r.ordinal, r.model, r.stop_reason, c.failure
		FROM runs r JOIN run_control c ON c.run_id = r.id
		WHERE r.conversation_id = ? AND r.ordinal >= ? AND r.ordinal <= ? ORDER BY r.ordinal DESC LIMIT ?)
		ORDER BY ordinal`, id.s, w.From, through, last)
	return list, err
}

// inputs returns run's inputs in the order they were sent.
func inputs(q querier, run int64) ([]input, error) {
	var list []input
	err := each(q, func(rows *sql.Rows) error {
		var in input
		var sent int64
		if err := rows.Scan(&in.id, &in.text, &in.key, &sent, &in.state, &in.after); err != nil {
			return err
		}
		in.sent = time.UnixMilli(sent)
		list = append(list, in)
		return nil
	}, `SELECT id, text, COALESCE(key, ''), sent_ms, state, COALESCE(after_attempt, 0) FROM inputs WHERE run_id = ? ORDER BY id`, run)
	return list, err
}

// joinedAfter returns the inputs in list that joined after attempt n, or
// before the first turn when n is 0.
func joinedAfter(list []input, n int) []input {
	var joined []input
	for _, in := range list {
		if in.state == inputJoined && in.after == n {
			joined = append(joined, in)
		}
	}
	return joined
}

// storedInputs returns list as Read gives it to a frontend.
func storedInputs(list []input) []Input {
	var out []Input
	for _, in := range list {
		out = append(out, in.stored())
	}
	return out
}

// history returns the messages to send for r: every earlier run, then r so
// far. A run sends the inputs that joined before its first turn, then for
// each turn the turn's last attempt, the results of its calls, and the inputs
// that joined after them. Failed attempts of a turn are never sent, and
// neither are inputs that did not join.
func (h *Harness) history(id ID, r run) ([]model.HistoryMessage, error) {
	list, err := runs(h.db, id, Window{}, r.ordinal)
	if err != nil {
		return nil, err
	}
	var msgs []model.HistoryMessage
	for _, sr := range list {
		ins, err := inputs(h.db, sr.id)
		if err != nil {
			return nil, err
		}
		for _, in := range joinedAfter(ins, 0) {
			msgs = append(msgs, in.message())
		}
		s, err := load(h.db, sr.run)
		if err != nil {
			return nil, err
		}
		for i, a := range s.attempts {
			final := sr.reason != "" && i == len(s.attempts)-1
			if !a.closesTurn() && !final {
				continue
			}
			reason := sr.reason // the last attempt ended the way the run did
			if a.closesTurn() {
				reason = model.Stop
			}
			msg, err := message(h.db, sr.id, a.n, sr.model, reason)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, msg)
			for _, c := range a.calls {
				if c.result != nil {
					msgs = append(msgs, *c.result)
				}
			}
			for _, in := range joinedAfter(ins, a.n) {
				msgs = append(msgs, in.message())
			}
		}
	}
	return msgs, nil
}

func message(q querier, run int64, n int, slug string, reason model.StopReason) (model.Message, error) {
	texts := map[int]*strings.Builder{}
	opaque := map[int]string{}
	calls := map[int]model.ToolCall{}
	size := 0
	grow := func(part int) { size = max(size, part+1) }

	err := each(q, func(rows *sql.Rows) error {
		var part int
		var text string
		if err := rows.Scan(&part, &text); err != nil {
			return err
		}
		if texts[part] == nil {
			texts[part] = new(strings.Builder)
		}
		texts[part].WriteString(text)
		grow(part)
		return nil
	}, `SELECT part_no, text FROM deltas WHERE run_id = ? AND attempt_no = ? ORDER BY seq`, run, n)
	if err != nil {
		return model.Message{}, err
	}
	err = each(q, func(rows *sql.Rows) error {
		var part int
		var o string
		if err := rows.Scan(&part, &o); err != nil {
			return err
		}
		opaque[part] = o
		grow(part)
		return nil
	}, `SELECT part_no, opaque FROM parts WHERE run_id = ? AND attempt_no = ?`, run, n)
	if err != nil {
		return model.Message{}, err
	}
	err = each(q, func(rows *sql.Rows) error {
		var part int
		var c model.ToolCall
		if err := rows.Scan(&part, &c.ID, &c.Name, &c.Arguments, &c.Opaque); err != nil {
			return err
		}
		calls[part] = c
		grow(part)
		return nil
	}, `SELECT part_no, call_id, name, arguments, opaque FROM tool_calls WHERE run_id = ? AND attempt_no = ?`, run, n)
	if err != nil {
		return model.Message{}, err
	}

	msg := model.Message{Role: model.RoleAssistant, Model: slug, StopReason: reason}
	for part := range size {
		if c, ok := calls[part]; ok {
			msg.Content = append(msg.Content, c)
			continue
		}
		t := model.Text{Opaque: opaque[part]}
		if b := texts[part]; b != nil {
			t.Text = b.String()
		}
		msg.Content = append(msg.Content, t)
	}
	return msg, nil
}

// Read returns the runs of the conversation that w picks, with every turn,
// attempt and tool call. It takes no lock, so it can read a conversation
// another process is running. It reads in one transaction, so a run in
// progress shows as one commit left it.
func (h *Harness) Read(id ID, w Window) (Conversation, error) {
	// A read-only transaction begins deferred, not with the write lock
	// _txlock=immediate takes, so it does not wait for another process's run.
	tx, err := h.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Conversation{}, err
	}
	defer tx.Rollback()
	if err := exists(tx, id); err != nil {
		return Conversation{}, err
	}
	dir, err := workdir(tx, id)
	if err != nil {
		return Conversation{}, err
	}
	list, err := runs(tx, id, w, int(^uint(0)>>1))
	if err != nil {
		return Conversation{}, err
	}
	c := Conversation{ID: id, Dir: dir}
	for _, sr := range list {
		s, err := load(tx, sr.run)
		if err != nil {
			return Conversation{}, err
		}
		ins, err := inputs(tx, sr.id)
		if err != nil {
			return Conversation{}, err
		}
		out := Run{Ordinal: sr.ordinal, Model: sr.model, StopReason: sr.reason, Failure: sr.failure}
		for _, in := range ins {
			switch in.state {
			case inputWaiting:
				out.Waiting = append(out.Waiting, in.stored())
			case inputDropped:
				out.Dropped = append(out.Dropped, in.stored())
			}
		}
		turn := Turn{Inputs: storedInputs(joinedAfter(ins, 0))}
		for i, a := range s.attempts {
			msg, err := message(tx, sr.id, a.n, sr.model, a.reason)
			if err != nil {
				return Conversation{}, err
			}
			var seq int
			err = tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM deltas WHERE run_id = ? AND attempt_no = ?`, sr.id, a.n).Scan(&seq)
			if err != nil {
				return Conversation{}, err
			}
			turn.Attempts = append(turn.Attempts, Attempt{Answer: msg, Failure: a.failure, Kind: a.kind, Seq: seq})
			if !a.closesTurn() && i < len(s.attempts)-1 {
				continue
			}
			for _, cs := range a.calls {
				call := Call{Call: cs.call, Result: cs.result}
				if tr, ok := cs.lastRun(); ok {
					call.Output = tr.out
				}
				turn.Calls = append(turn.Calls, call)
			}
			out.Turns = append(out.Turns, turn)
			turn = Turn{Inputs: storedInputs(joinedAfter(ins, a.n))}
		}
		c.Runs = append(c.Runs, out)
	}
	return c, nil
}
