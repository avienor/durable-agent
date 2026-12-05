package durable

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/avienor/durable-agent/model"
	"github.com/avienor/durable-agent/tool"
)

// choice is the model a run asks and the effort it asks at.
type choice struct {
	model  string
	effort model.Effort
}

type run struct {
	id      int64
	ordinal int
	choice
}

type inputState string

const (
	inputWaiting inputState = "waiting"
	inputJoined  inputState = "joined"
	inputDropped inputState = "dropped"
)

type input struct {
	id      int64
	text    string
	key     string
	sent    time.Time
	state   inputState
	after   int
	compact bool
}

func (in input) message() model.Message {
	msg := model.UserText(in.text)
	msg.Sent = in.sent
	return msg
}

func (in input) stored() Input {
	return Input{Text: in.text, Key: in.key, Sent: in.sent, Compact: in.compact}
}

type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// the database has one connection and open rows hold it:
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

func exists(q querier, id ID) error {
	err := q.QueryRow(`SELECT 1 FROM conversations WHERE id = ?`, id.s).Scan(new(int))
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w %s", ErrNotFound, id)
	}
	return err
}

func (h *Harness) accept(id ID, in Input, ch choice) (run, InputID, error) {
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
	if in.Compact {
		if err := exists(tx, id); errors.Is(err, ErrNotFound) {
			return run{}, InputID{}, errors.New("a new conversation has nothing to compact")
		} else if err != nil {
			return run{}, InputID{}, err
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
		if r, err = h.startRun(tx, id, ch); err != nil {
			return run{}, InputID{}, err
		}
		state = inputJoined
	}
	var stored InputID
	err = tx.QueryRow(`INSERT INTO inputs (run_id, text, state, key, sent_ms, compact) VALUES (?, ?, ?, NULLIF(?, ''), ?, ?) RETURNING id`,
		r.id, in.Text, state, in.Key, sent.UnixMilli(), in.Compact).Scan(&stored.n)
	if err != nil {
		return run{}, InputID{}, err
	}
	if !found {
		if err := openAttempt(tx, r, 1, now, 0); err != nil {
			return run{}, InputID{}, err
		}
	}
	return r, stored, tx.Commit()
}

func keyed(q querier, id ID, key string) (r run, in InputID, found bool, err error) {
	err = q.QueryRow(`SELECT runs.id, runs.ordinal, runs.model, runs.effort, inputs.id FROM inputs JOIN runs ON runs.id = inputs.run_id
		WHERE runs.conversation_id = ? AND inputs.key = ?`, id.s, key).
		Scan(&r.id, &r.ordinal, &r.model, &r.effort, &in.n)
	if errors.Is(err, sql.ErrNoRows) {
		return run{}, InputID{}, false, nil
	}
	return r, in, err == nil, err
}

func (h *Harness) startRun(tx *sql.Tx, id ID, ch choice) (run, error) {
	r := run{choice: ch}
	err := tx.QueryRow(`SELECT COALESCE(MAX(ordinal), 0) + 1 FROM runs WHERE conversation_id = ?`, id.s).Scan(&r.ordinal)
	if err != nil {
		return run{}, err
	}
	err = tx.QueryRow(`INSERT INTO runs (conversation_id, ordinal, model, effort) VALUES (?, ?, ?, ?) RETURNING id`,
		id.s, r.ordinal, r.model, r.effort).Scan(&r.id)
	if err != nil {
		return run{}, err
	}
	if _, err := tx.Exec(`INSERT INTO run_control (run_id, max_turns) VALUES (?, ?)`, r.id, h.cfg.MaxTurns); err != nil {
		return run{}, err
	}
	return r, nil
}

func waitingInputs(tx *sql.Tx, r run) ([]input, error) {
	var list []input
	err := each(tx, func(rows *sql.Rows) error {
		in := input{state: inputWaiting}
		if err := rows.Scan(&in.id, &in.text, &in.compact); err != nil {
			return err
		}
		list = append(list, in)
		return nil
	}, `SELECT id, text, compact FROM inputs WHERE run_id = ? AND state = 'waiting' ORDER BY id`, r.id)
	return list, err
}

func (h *Harness) settleInputs(tx *sql.Tx, r run, answered bool, next choice) ([]input, error) {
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
	if err != nil {
		return nil, err
	}
	return waiting, openAttempt(tx, successor, 1, h.now(), 0)
}

func (h *Harness) lastChoice(id ID) (choice, error) {
	var ch choice
	err := h.db.QueryRow(`SELECT model, effort FROM runs WHERE conversation_id = ? ORDER BY ordinal DESC LIMIT 1`, id.s).Scan(&ch.model, &ch.effort)
	if errors.Is(err, sql.ErrNoRows) {
		return choice{}, fmt.Errorf("conversation %s has no run to take a model from", id)
	}
	return ch, err
}

func (h *Harness) adoptDir(q querier, id ID) error {
	if h.cfg.Dir == "" {
		return nil
	}
	_, err := q.Exec(`INSERT INTO workdirs (conversation_id, dir) VALUES (?, ?) ON CONFLICT DO NOTHING`, id.s, h.cfg.Dir)
	return err
}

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
	err = q.QueryRow(`SELECT id, ordinal, model, effort FROM runs WHERE conversation_id = ? AND ended_ms IS NULL`, id.s).
		Scan(&r.id, &r.ordinal, &r.model, &r.effort)
	if errors.Is(err, sql.ErrNoRows) {
		return run{}, false, nil
	}
	return r, err == nil, err
}

// A single statement outside a transaction is a commit of its own.
func (h *Harness) appendDelta(r run, n, seq int, d model.TextDelta) error {
	_, err := h.db.Exec(`INSERT INTO deltas (run_id, attempt_no, seq, part_no, text) VALUES (?, ?, ?, ?, ?)`,
		r.id, n, seq, d.Part, d.Text)
	if err != nil {
		return fmt.Errorf("store text: %w", err)
	}
	return nil
}

// A retry asks for what the attempt before it asked for.
func (h *Harness) startAttempt(r run, n int) error {
	_, err := h.db.Exec(`INSERT INTO attempts (run_id, number, started_ms, compaction)
		SELECT ?, ?, ?, compaction FROM attempts WHERE run_id = ? AND number = ?`, r.id, n, h.now().UnixMilli(), r.id, n-1)
	return err
}

func (h *Harness) startTurn(r run, n, window int) ([]input, error) {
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
	if err := openAttempt(tx, r, n, h.now(), window); err != nil {
		return nil, err
	}
	return joined, tx.Commit()
}

// every call in history needs a result.
func (h *Harness) endAttempt(r run, n int, msg model.Message, failure error, retryAt time.Time, next choice, window int) (ended bool, settled []input, err error) {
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

	tx, err := h.db.Begin()
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback()

	var follow *summaryPlan
	if !at.Valid {
		if ended, follow, err = afterAttempt(tx, r, n, msg, failure, window); err != nil {
			return false, nil, err
		}
	}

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
	_, err = tx.Exec(`UPDATE attempts SET ended_ms = ?, stop_reason = ?, failure = ?, failure_kind = ?, retry_at_ms = ?, input_tokens = ?, output_tokens = ?
		WHERE run_id = ? AND number = ?`,
		now, msg.StopReason, why, kind, at, msg.Usage.Input, msg.Usage.Output, r.id, n)
	if err != nil {
		return false, nil, err
	}
	if follow != nil {
		if err := openSummary(tx, r, n+1, h.now(), *follow); err != nil {
			return false, nil, err
		}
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

// afterAttempt decides what follows attempt n of r, which ended with msg
// and no retry: the end of the run, a summary, or neither, when the run
// goes on to its next turn or tool round. An abort leaves no summary to
// open, as the run stops at the next step.
//
// An answer that took more than the threshold is followed by a summary,
// and so is a request the model refused as too big, once per turn and when
// there is an older turn to summarize. A summary request the model refused
// as too big is asked again for half of what it sent, until that is too
// small to try.
func afterAttempt(tx *sql.Tx, r run, n int, msg model.Message, failure error, window int) (ended bool, follow *summaryPlan, err error) {
	s, err := load(tx, r)
	if err != nil {
		return false, nil, err
	}
	i := len(s.attempts) - 1
	overflow := errors.Is(failure, model.ErrContextOverflow)
	if !s.attempts[i].summary() {
		switch {
		case overflow && s.aborting:
			return false, nil, nil
		case overflow && !s.recovered(i):
			p := summaryPlan{reason: CompactOverflow, budget: summaryBudget(window)}
			pl, err := plan(tx, r, n+1, p)
			if err != nil || pl.covered == 0 {
				return err == nil, nil, err
			}
			return false, &p, nil
		case msg.StopReason != model.Stop:
			return true, nil, nil
		case len(msg.ToolCalls()) > 0:
			return false, nil, nil
		case !s.aborting && threshold(window) > 0 && msg.Usage.Input+msg.Usage.Output > threshold(window):
			return false, &summaryPlan{reason: CompactThreshold, budget: summaryBudget(window)}, nil
		}
		return true, nil, nil
	}

	id, err := conversationOf(tx, r)
	if err != nil {
		return false, nil, err
	}
	in, err := summaryInput(tx, id, r, s.attempts[i].compaction)
	if err != nil {
		return false, nil, err
	}
	switch {
	case overflow && s.aborting:
		return false, nil, nil
	case overflow:
		sent := tokens(in.request(r.choice).Messages[0].(model.Message).Text())
		if sent/2 < minBudget(window) {
			return true, nil, nil
		}
		in.plan.budget = sent / 2
		return false, &in.plan, nil
	case msg.StopReason != model.Stop:
		return true, nil, nil
	case in.partial && s.aborting:
		return false, nil, nil
	case in.partial:
		return false, &in.plan, nil
	}
	// The run goes on when the summary came between a tool round and the
	// next turn, before a message that waits for an answer, or before a
	// turn the model refused as too big.
	var waits bool
	err = tx.QueryRow(`WITH t AS (SELECT COALESCE(MAX(number), 0) AS n FROM attempts WHERE run_id = ? AND number < ? AND compaction IS NULL)
		SELECT EXISTS (SELECT 1 FROM inputs, t WHERE run_id = ? AND state = 'joined' AND compact = 0 AND COALESCE(after_attempt, 0) >= t.n)
			OR EXISTS (SELECT 1 FROM tool_calls, t WHERE run_id = ? AND attempt_no = t.n)
			OR EXISTS (SELECT 1 FROM attempts, t WHERE run_id = ? AND number = t.n AND stop_reason <> 'stop')
		FROM t`, r.id, n, r.id, r.id, r.id).Scan(&waits)
	if err != nil {
		return false, nil, err
	}
	return !waits, nil, nil
}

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
	settled, err := h.settleInputs(tx, r, false, choice{})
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

func (h *Harness) requestAbort(r run) error {
	_, err := h.db.Exec(`UPDATE run_control SET abort_requested_ms = ? WHERE run_id = ? AND abort_requested_ms IS NULL`,
		h.now().UnixMilli(), r.id)
	return err
}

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

func (h *Harness) storeResult(r run, attempt, part int, res model.ToolResultMessage) error {
	return setResult(h.db, r, attempt, part, res)
}

func setResult(q querier, r run, attempt, part int, res model.ToolResultMessage) error {
	_, err := q.Exec(`UPDATE tool_calls SET result = ?, is_error = ? WHERE run_id = ? AND attempt_no = ? AND part_no = ?`,
		res.Text, res.IsError, r.id, attempt, part)
	return err
}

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
	settled, err := h.settleInputs(tx, r, false, choice{})
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("store the end of an aborted run: %w", err)
	}
	return results, settled, nil
}

func (h *Harness) recover(r run, f *frontend) (Event, error) {
	s, err := load(h.db, r)
	if err != nil {
		return nil, err
	}
	if s.aborting {
		return nil, nil
	}
	i := len(s.attempts) - 1
	last := s.attempts[i]
	if !last.ended {
		_, nth := s.position(i)
		msg := model.Message{Role: model.RoleAssistant, Model: r.model, StopReason: model.StopError}
		at, retry := h.retryAt(nth, msg, errInterrupted)
		_, settled, err := h.endAttempt(r, last.n, msg, errInterrupted, at, choice{}, 0)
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
			failure = fmt.Errorf("not run again: durable-agent stopped during this call %d times", crashes)
		case tr.replay == tool.Safe && have && current.Replay == tool.Safe:
			continue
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

	byNumber := map[int]int{}
	err = each(q, func(rows *sql.Rows) error {
		var a attemptState
		var reason, failure, kind sql.NullString
		var retryAt sql.NullInt64
		if err := rows.Scan(&a.n, &a.ended, &reason, &failure, &kind, &retryAt, &a.usage.Input, &a.usage.Output, &a.compaction); err != nil {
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
	}, `SELECT number, ended_ms IS NOT NULL, stop_reason, failure, failure_kind, retry_at_ms, input_tokens, output_tokens, COALESCE(compaction, 0)
		FROM attempts WHERE run_id = ? ORDER BY number`, r.id)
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

type storedRun struct {
	run
	reason  model.StopReason
	failure string
}

func runs(q querier, id ID, w Window, through int) ([]storedRun, error) {
	last := w.Last
	if last == 0 {
		last = -1 // SQLite's LIMIT for no limit
	}
	var list []storedRun
	err := each(q, func(rows *sql.Rows) error {
		var s storedRun
		var reason, failure sql.NullString
		if err := rows.Scan(&s.id, &s.ordinal, &s.model, &s.effort, &reason, &failure); err != nil {
			return err
		}
		s.reason, s.failure = model.StopReason(reason.String), failure.String
		list = append(list, s)
		return nil
	}, `SELECT * FROM (SELECT r.id, r.ordinal, r.model, r.effort, r.stop_reason, c.failure
		FROM runs r JOIN run_control c ON c.run_id = r.id
		WHERE r.conversation_id = ? AND r.ordinal >= ? AND r.ordinal <= ? ORDER BY r.ordinal DESC LIMIT ?)
		ORDER BY ordinal`, id.s, w.From, through, last)
	return list, err
}

func inputs(q querier, run int64) ([]input, error) {
	var list []input
	err := each(q, func(rows *sql.Rows) error {
		var in input
		var sent int64
		if err := rows.Scan(&in.id, &in.text, &in.key, &sent, &in.state, &in.after, &in.compact); err != nil {
			return err
		}
		in.sent = time.UnixMilli(sent)
		list = append(list, in)
		return nil
	}, `SELECT id, text, COALESCE(key, ''), sent_ms, state, COALESCE(after_attempt, 0), compact FROM inputs WHERE run_id = ? ORDER BY id`, run)
	return list, err
}

func joinedAfter(list []input, n int) []input {
	var joined []input
	for _, in := range list {
		if in.state == inputJoined && in.after == n {
			joined = append(joined, in)
		}
	}
	return joined
}

// A compaction request is not one of the inputs a turn answers.
func storedInputs(list []input) []Input {
	var out []Input
	for _, in := range list {
		if !in.compact {
			out = append(out, in.stored())
		}
	}
	return out
}

func (h *Harness) history(id ID, r run) ([]model.HistoryMessage, error) {
	summary, segs, err := activeHistory(h.db, id, r)
	if err != nil {
		return nil, err
	}
	var msgs []model.HistoryMessage
	if summary != "" {
		msgs = append(msgs, summaryMessage(summary))
	}
	for _, s := range segs {
		msgs = append(msgs, s.msgs...)
	}
	return msgs, nil
}

// boundary is where a turn starts: after attempt after of run run, 0 being
// the run's start.
type boundary struct {
	run   int64
	after int
}

// segment is one turn of history: the inputs that joined at its start, then
// the answer to them and the answer's tool results. A segment without an
// answer yet is the turn a request asks.
type segment struct {
	at       boundary
	msgs     []model.HistoryMessage
	answered bool
}

// activeHistory returns what a turn of run through sends: the summary of
// the newest compaction placed so far, empty if none, and the turns it kept
// and every turn after, through those stored so far.
func activeHistory(q querier, id ID, through run) (summary string, segs []segment, err error) {
	var from boundary
	var fromOrdinal, summaryAttempt int
	var summaryRun int64
	err = q.QueryRow(`SELECT c.kept_run, c.kept_after, kept.ordinal, a.run_id, a.number
		FROM compactions c
		JOIN attempts a ON a.run_id = c.run_id AND a.compaction = c.attempt_no AND a.stop_reason = 'stop'
		JOIN runs r ON r.id = c.run_id
		JOIN runs kept ON kept.id = c.kept_run
		WHERE r.conversation_id = ? AND r.ordinal <= ?
		ORDER BY r.ordinal DESC, a.number DESC LIMIT 1`, id.s, through.ordinal).
		Scan(&from.run, &from.after, &fromOrdinal, &summaryRun, &summaryAttempt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return "", nil, err
	default:
		msg, err := message(q, summaryRun, attemptState{n: summaryAttempt}, through.model, model.Stop)
		if err != nil {
			return "", nil, err
		}
		summary = msg.Text()
	}

	list, err := runs(q, id, Window{From: fromOrdinal}, through.ordinal)
	if err != nil {
		return "", nil, err
	}
	for _, sr := range list {
		ins, err := inputs(q, sr.id)
		if err != nil {
			return "", nil, err
		}
		s, err := load(q, sr.run)
		if err != nil {
			return "", nil, err
		}
		start := 0
		if sr.id == from.run {
			start = from.after
		}
		seg := segment{at: boundary{sr.id, start}}
		join := func(after int) {
			for _, in := range joinedAfter(ins, after) {
				if !in.compact {
					seg.msgs = append(seg.msgs, in.message())
				}
			}
		}
		join(start)
		for i, a := range s.attempts {
			if a.n <= start {
				continue
			}
			end := s.endsTurn(i)
			final := sr.reason != "" && i == len(s.attempts)-1
			if !a.summary() && (end || final) {
				reason := sr.reason
				if end {
					reason = model.Stop
				}
				msg, err := message(q, sr.id, a, sr.model, reason)
				if err != nil {
					return "", nil, err
				}
				seg.msgs = append(seg.msgs, msg)
				for _, c := range a.calls {
					if c.result != nil {
						seg.msgs = append(seg.msgs, *c.result)
					}
				}
				seg.answered = true
			}
			// A summary placed while a turn waits for its answer, as after
			// the model refused it as too big, does not split the turn.
			if a.closesTurn() || a.placed() && (seg.answered || len(seg.msgs) == 0) {
				if len(seg.msgs) > 0 {
					segs = append(segs, seg)
				}
				seg = segment{at: boundary{sr.id, a.n}}
			}
			join(a.n)
		}
		if len(seg.msgs) > 0 {
			segs = append(segs, seg)
		}
	}
	return summary, segs, nil
}

// openAttempt inserts attempt n of r, which starts a turn. It asks for a
// summary instead when compaction requests joined just before it, or when
// the attempt before it took more than the threshold of window.
func openAttempt(tx *sql.Tx, r run, n int, now time.Time, window int) error {
	var requested bool
	var focus []string
	err := each(tx, func(rows *sql.Rows) error {
		var text string
		if err := rows.Scan(&text); err != nil {
			return err
		}
		requested = true
		if text != "" {
			focus = append(focus, text)
		}
		return nil
	}, `SELECT text FROM inputs WHERE run_id = ? AND state = 'joined' AND compact = 1 AND COALESCE(after_attempt, 0) = ? ORDER BY id`, r.id, n-1)
	if err != nil {
		return err
	}
	if requested {
		return openSummary(tx, r, n, now, summaryPlan{reason: CompactManual, focus: strings.Join(focus, "\n"), budget: summaryBudget(window)})
	}
	if limit := threshold(window); limit > 0 && n > 1 {
		var turn bool
		var took int
		err := tx.QueryRow(`SELECT compaction IS NULL, input_tokens + output_tokens FROM attempts WHERE run_id = ? AND number = ?`, r.id, n-1).
			Scan(&turn, &took)
		if err != nil {
			return err
		}
		// A summary's own tokens say nothing of the history after it.
		if turn && took > limit {
			return openSummary(tx, r, n, now, summaryPlan{reason: CompactThreshold, budget: summaryBudget(window)})
		}
	}
	_, err = tx.Exec(`INSERT INTO attempts (run_id, number, started_ms) VALUES (?, ?, ?)`, r.id, n, now.UnixMilli())
	return err
}

// summaryPlan is what a compaction asks: why, what the user wants the
// summary to keep, and how many estimated tokens of conversation one
// request may take, 0 being no limit.
type summaryPlan struct {
	reason CompactionReason
	focus  string
	budget int
}

// openSummary inserts attempt n of r as a request for a summary, and pins
// the turns the summary covers in the same commit, so that a retry after a
// crash asks for the same summary.
func openSummary(tx *sql.Tx, r run, n int, now time.Time, p summaryPlan) error {
	if _, err := tx.Exec(`INSERT INTO attempts (run_id, number, started_ms, compaction) VALUES (?, ?, ?, ?)`, r.id, n, now.UnixMilli(), n); err != nil {
		return err
	}
	return pin(tx, r, n, p)
}

// budgetSummary gives the compaction that attempt c of r opened the budget
// of window, when it has none. Send opens a run's first attempt without
// knowing the window, so the run sets the budget before it asks for the
// summary, after a crash too. No summary was placed yet, so nothing that
// later requests send changes.
func (h *Harness) budgetSummary(r run, c, window int) error {
	if window <= 0 {
		return nil
	}
	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var p summaryPlan
	err = tx.QueryRow(`SELECT reason, focus, budget FROM compactions WHERE run_id = ? AND attempt_no = ?`, r.id, c).Scan(&p.reason, &p.focus, &p.budget)
	if err != nil || p.budget > 0 {
		return err
	}
	p.budget = summaryBudget(window)
	if _, err := tx.Exec(`DELETE FROM compactions WHERE run_id = ? AND attempt_no = ?`, r.id, c); err != nil {
		return err
	}
	if err := pin(tx, r, c, p); err != nil {
		return err
	}
	return tx.Commit()
}

// pinned is the turns a summary covers: those before kept. covered counts
// them, and partial tells that turns before kept remain for another part.
type pinned struct {
	kept    boundary
	covered int
	partial bool
}

// plan returns the turns the summary that attempt n of r would ask for
// covers. It never covers a turn that waits for its answer. When the turns
// do not fit the budget, it covers the oldest that do and is partial, and
// another compaction follows it for the rest. Each part covers at least one
// turn.
func plan(tx *sql.Tx, r run, n int, p summaryPlan) (pinned, error) {
	id, err := conversationOf(tx, r)
	if err != nil {
		return pinned{}, err
	}
	summary, segs, err := activeHistory(tx, id, r)
	if err != nil {
		return pinned{}, err
	}
	open := len(segs)
	if open > 0 && !segs[open-1].answered {
		open--
	}
	sizes := make([]int, open)
	for i, s := range segs[:open] {
		for _, m := range s.msgs {
			sizes[i] += estimate(m)
		}
	}
	// A request that did not fit keeps no answered turn, so its retry sends
	// as little as it can.
	keep := keepTokens
	if p.reason == CompactOverflow {
		keep = 0
	}
	end := cut(sizes, keep)
	whole := end
	if p.budget > 0 {
		used := 0
		if summary != "" {
			used = tokens(serialize([]model.HistoryMessage{summaryMessage(summary)}))
		}
		for i := range whole {
			used += tokens(serialize(segs[i].msgs))
			if used > p.budget && i > 0 {
				end = i
				break
			}
		}
	}
	pl := pinned{kept: boundary{r.id, n - 1}, covered: end, partial: end < whole}
	if end < len(segs) {
		pl.kept = segs[end].at
	}
	return pl, nil
}

// pin stores the turns the summary that attempt n of r asks for covers.
func pin(tx *sql.Tx, r run, n int, p summaryPlan) error {
	pl, err := plan(tx, r, n, p)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO compactions (run_id, attempt_no, reason, focus, kept_run, kept_after, budget, partial) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.id, n, p.reason, p.focus, pl.kept.run, pl.kept.after, p.budget, pl.partial)
	return err
}

func conversationOf(q querier, r run) (ID, error) {
	var conv string
	err := q.QueryRow(`SELECT conversation_id FROM runs WHERE id = ?`, r.id).Scan(&conv)
	return ID{conv}, err
}

// summarized is what a compaction asks the model to summarize: the summary
// before it, empty if none, and the turns it covers.
type summarized struct {
	carried string
	msgs    []model.HistoryMessage
	plan    summaryPlan
	partial bool
}

func (s summarized) request(ch choice) model.Request {
	return summaryRequest(ch, s.carried, s.msgs, s.plan.focus, s.plan.budget)
}

// summaryInput returns what the compaction that attempt c of r opened
// summarizes.
func summaryInput(q querier, id ID, r run, c int) (summarized, error) {
	var s summarized
	var kept boundary
	err := q.QueryRow(`SELECT reason, focus, budget, partial, kept_run, kept_after FROM compactions WHERE run_id = ? AND attempt_no = ?`, r.id, c).
		Scan(&s.plan.reason, &s.plan.focus, &s.plan.budget, &s.partial, &kept.run, &kept.after)
	if err != nil {
		return summarized{}, err
	}
	carried, segs, err := activeHistory(q, id, r)
	if err != nil {
		return summarized{}, err
	}
	s.carried = carried
	for _, seg := range segs {
		if seg.at == kept {
			break
		}
		s.msgs = append(s.msgs, seg.msgs...)
	}
	return s, nil
}

// summaryFor asks for the summary of the compaction that attempt c of r
// opened.
func (h *Harness) summaryFor(id ID, r run, c int) (model.Request, CompactionReason, error) {
	s, err := summaryInput(h.db, id, r, c)
	if err != nil {
		return model.Request{}, "", err
	}
	return s.request(r.choice), s.plan.reason, nil
}

func message(q querier, run int64, a attemptState, slug string, reason model.StopReason) (model.Message, error) {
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
	}, `SELECT part_no, text FROM deltas WHERE run_id = ? AND attempt_no = ? ORDER BY seq`, run, a.n)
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
	}, `SELECT part_no, opaque FROM parts WHERE run_id = ? AND attempt_no = ?`, run, a.n)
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
	}, `SELECT part_no, call_id, name, arguments, opaque FROM tool_calls WHERE run_id = ? AND attempt_no = ?`, run, a.n)
	if err != nil {
		return model.Message{}, err
	}

	msg := model.Message{Role: model.RoleAssistant, Model: slug, StopReason: reason, Usage: a.usage}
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
		out := Run{Ordinal: sr.ordinal, Model: sr.model, Effort: sr.effort, StopReason: sr.reason, Failure: sr.failure}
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
			msg, err := message(tx, sr.id, a, sr.model, a.reason)
			if err != nil {
				return Conversation{}, err
			}
			var seq int
			err = tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM deltas WHERE run_id = ? AND attempt_no = ?`, sr.id, a.n).Scan(&seq)
			if err != nil {
				return Conversation{}, err
			}
			at := Attempt{Answer: msg, Failure: a.failure, Kind: a.kind, Seq: seq}
			if a.summary() {
				if a.n == a.compaction {
					cp := Compaction{Before: len(out.Turns)}
					err := tx.QueryRow(`SELECT reason, focus FROM compactions WHERE run_id = ? AND attempt_no = ?`, sr.id, a.n).Scan(&cp.Reason, &cp.Focus)
					if err != nil {
						return Conversation{}, err
					}
					out.Compactions = append(out.Compactions, cp)
				}
				cp := &out.Compactions[len(out.Compactions)-1]
				cp.Attempts = append(cp.Attempts, at)
				turn.Inputs = append(turn.Inputs, storedInputs(joinedAfter(ins, a.n))...)
				continue
			}
			turn.Attempts = append(turn.Attempts, at)
			if !s.endsTurn(i) && i < len(s.attempts)-1 {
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
