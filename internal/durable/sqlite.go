package durable

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/avienor/iona/internal/model"
	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// schemaVersion is the version of the layout in schemaV1 and schemaV2. A
// database that states a version openDB does not know was written by
// another Iona, and openDB refuses it rather than misread it.
const schemaVersion = 2

// schemaV1 stores each piece of state once. A run's messages are not stored as
// messages: the question is a run's column, and the answer is put together
// from the run's last attempt.
//
// A row whose ended_ms is NULL is unfinished. The partial indexes allow one
// unfinished run per conversation and one unfinished attempt per run.
const schemaV1 = `
CREATE TABLE conversations (
	id         TEXT PRIMARY KEY,
	created_ms INTEGER NOT NULL
) STRICT;

CREATE TABLE runs (
	id              INTEGER PRIMARY KEY,
	conversation_id TEXT NOT NULL REFERENCES conversations(id),
	ordinal         INTEGER NOT NULL CHECK (ordinal >= 1),
	question        TEXT NOT NULL,
	model           TEXT NOT NULL,
	ended_ms        INTEGER,
	stop_reason     TEXT CHECK (stop_reason IN ('stop', 'error', 'aborted')),
	UNIQUE (conversation_id, ordinal),
	CHECK ((ended_ms IS NULL) = (stop_reason IS NULL))
) STRICT;

CREATE UNIQUE INDEX one_unfinished_run ON runs (conversation_id) WHERE ended_ms IS NULL;

CREATE TABLE attempts (
	run_id      INTEGER NOT NULL REFERENCES runs(id),
	number      INTEGER NOT NULL CHECK (number >= 1),
	started_ms  INTEGER NOT NULL,
	ended_ms    INTEGER,
	stop_reason TEXT CHECK (stop_reason IN ('stop', 'error', 'aborted')),
	failure     TEXT,    -- why it did not stop, for iona show
	retry_at_ms INTEGER, -- when the next attempt may start, if one follows
	PRIMARY KEY (run_id, number),
	CHECK ((ended_ms IS NULL) = (stop_reason IS NULL)),
	CHECK ((stop_reason = 'stop') = (failure IS NULL) OR ended_ms IS NULL)
) STRICT;

CREATE UNIQUE INDEX one_unfinished_attempt ON attempts (run_id) WHERE ended_ms IS NULL;

-- deltas holds the text exactly as the caller was given it, in order.
CREATE TABLE deltas (
	run_id     INTEGER NOT NULL,
	attempt_no INTEGER NOT NULL,
	seq        INTEGER NOT NULL CHECK (seq >= 1),
	part_no    INTEGER NOT NULL CHECK (part_no >= 0),
	text       TEXT NOT NULL,
	PRIMARY KEY (run_id, attempt_no, seq),
	FOREIGN KEY (run_id, attempt_no) REFERENCES attempts(run_id, number)
) STRICT;

-- parts holds the opaque data OpenAI needs back, which arrives only when the
-- attempt ends.
CREATE TABLE parts (
	run_id     INTEGER NOT NULL,
	attempt_no INTEGER NOT NULL,
	part_no    INTEGER NOT NULL CHECK (part_no >= 0),
	opaque     TEXT NOT NULL,
	PRIMARY KEY (run_id, attempt_no, part_no),
	FOREIGN KEY (run_id, attempt_no) REFERENCES attempts(run_id, number)
) STRICT;
`

// schemaV2 adds tools and runs of many turns to schemaV1, and changes none
// of its tables. Turns are not stored: an attempt that stopped with tool
// calls ends a turn, and the next attempt starts the next one.
const schemaV2 = `
-- workdirs holds the directory a conversation's tools run in: where it was
-- created, or for a conversation from schema version 1, where it was first
-- run with tools.
CREATE TABLE workdirs (
	conversation_id TEXT PRIMARY KEY REFERENCES conversations(id),
	dir             TEXT NOT NULL
) STRICT;

-- run_control holds what a run keeps from its start to its end, and the
-- mark that the user stopped it. The mark is committed before anything is
-- stopped, so a crash during the stopping cannot pass for a crash in a tool.
CREATE TABLE run_control (
	run_id             INTEGER PRIMARY KEY REFERENCES runs(id),
	max_turns          INTEGER NOT NULL CHECK (max_turns >= 0), -- 0: no limit
	abort_requested_ms INTEGER
) STRICT;

-- tool_calls holds the tool calls of every attempt, as parts of its message,
-- and each call's result once it has one. Only the calls of an attempt that
-- stopped are run, and each of those ends with a result.
CREATE TABLE tool_calls (
	run_id     INTEGER NOT NULL,
	attempt_no INTEGER NOT NULL,
	part_no    INTEGER NOT NULL CHECK (part_no >= 0), -- place in the message, which orders the calls
	call_id    TEXT NOT NULL,
	name       TEXT NOT NULL,
	arguments  TEXT NOT NULL,
	opaque     TEXT NOT NULL,
	result     TEXT,    -- what the model reads
	is_error   INTEGER CHECK (is_error IN (0, 1)),
	PRIMARY KEY (run_id, attempt_no, part_no),
	FOREIGN KEY (run_id, attempt_no) REFERENCES attempts(run_id, number),
	CHECK ((result IS NULL) = (is_error IS NULL))
) STRICT;

-- tool_runs holds each time a call started. Its row is the call's intent:
-- it is committed before the tool runs, with the tool's declarations at
-- that time. An unended row in a conversation no process holds was cut off
-- by a crash. output is the run's bounded output, rewritten as it arrives.
CREATE TABLE tool_runs (
	run_id        INTEGER NOT NULL,
	attempt_no    INTEGER NOT NULL,
	part_no       INTEGER NOT NULL,
	number        INTEGER NOT NULL CHECK (number >= 1),
	replay        TEXT NOT NULL CHECK (replay IN ('safe', 'unsafe')),
	keep          TEXT NOT NULL CHECK (keep IN ('head', 'tail')),
	started_ms    INTEGER NOT NULL,
	ended_ms      INTEGER,
	ending        TEXT CHECK (ending IN ('returned', 'crashed', 'aborted')),
	output        TEXT NOT NULL DEFAULT '',
	dropped_lines INTEGER NOT NULL DEFAULT 0,
	dropped_bytes INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (run_id, attempt_no, part_no, number),
	FOREIGN KEY (run_id, attempt_no, part_no) REFERENCES tool_calls(run_id, attempt_no, part_no),
	CHECK ((ended_ms IS NULL) = (ending IS NULL))
) STRICT;

CREATE UNIQUE INDEX one_unended_tool_run ON tool_runs (run_id, attempt_no, part_no) WHERE ended_ms IS NULL;
`

// openDB opens the database at path and creates the schema in an empty one.
func openDB(path string) (*sql.DB, error) {
	// WAL lets iona show read while another process writes. With WAL,
	// synchronous NORMAL loses no commit when a process crashes, only when
	// the machine does, and a commit costs ~38µs on disk against FULL's
	// ~1.4ms (BenchmarkDeltaCommit). SQLite leaves foreign keys off unless
	// asked. _txlock=immediate takes the write lock at BEGIN, so a second
	// writer waits there (up to busy_timeout) instead of failing halfway
	// through its transaction. url.URL escapes the path, so a '#', '?' or
	// '%' in it stays part of the file's name instead of becoming URI syntax.
	// OmitHost leaves out "//", after which SQLite would read the first part
	// of a relative path as a host.
	dsn := url.URL{
		Scheme:   "file",
		OmitHost: true,
		Path:     path,
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate",
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	// One connection: this process writes one thing at a time, and a second
	// connection would only wait for SQLite's single write lock.
	db.SetMaxOpenConns(1)

	if err := ensureSchema(db, path); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// ensureSchema creates the schema in an empty database, adds version 2's
// tables to a version 1 database, accepts one at schemaVersion, and refuses
// anything else. It runs in one transaction, so two processes opening a
// database at once create or upgrade it once.
func ensureSchema(db *sql.DB, path string) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer tx.Rollback() // a no-op after Commit

	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read the schema version of %s: %w", path, err)
	}
	switch version {
	case schemaVersion:
		return nil
	case 1:
		if err := upgradeToV2(tx); err != nil {
			return fmt.Errorf("upgrade %s to schema version 2: %w", path, err)
		}
		return tx.Commit()
	case 0:
		// Version 0 is SQLite's default, so only an empty database is new.
		var objects int
		if err := tx.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&objects); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if objects != 0 {
			return fmt.Errorf("%s holds tables but no schema version, so Iona did not write it", path)
		}
	default:
		return fmt.Errorf("%s has schema version %d, and this iona knows only version %d", path, version, schemaVersion)
	}

	if _, err := tx.Exec(schemaV1); err != nil {
		return fmt.Errorf("create the schema in %s: %w", path, err)
	}
	if err := upgradeToV2(tx); err != nil {
		return fmt.Errorf("create the schema in %s: %w", path, err)
	}
	return tx.Commit()
}

// upgradeToV2 adds schemaV2 to a database at version 1. A run from version 1
// had no turn limit and was never stopped by an abort mark.
func upgradeToV2(tx *sql.Tx) error {
	if _, err := tx.Exec(schemaV2); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO run_control (run_id, max_turns) SELECT id, 0 FROM runs`); err != nil {
		return err
	}
	_, err := tx.Exec("PRAGMA user_version = 2")
	return err
}

// run is a stored run, as the harness needs it to send the run's request.
type run struct {
	id       int64
	ordinal  int
	question string
	model    string
}

// exists returns an error matching ErrNotFound if no conversation has id.
// q is the database or a transaction.
func exists(q interface {
	QueryRow(query string, args ...any) *sql.Row
}, id ID) error {
	err := q.QueryRow(`SELECT 1 FROM conversations WHERE id = ?`, id.s).Scan(new(int))
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w %s", ErrNotFound, id)
	}
	return err
}

// accept stores q as a new run of conversation id, with its first attempt
// started, in one commit. create says the conversation is new. An existing
// conversation must have no unfinished run.
func (h *Harness) accept(id ID, create bool, q Question) (run, error) {
	now := h.now().UnixMilli()
	tx, err := h.db.Begin()
	if err != nil {
		return run{}, err
	}
	defer tx.Rollback()

	if create {
		if _, err := tx.Exec(`INSERT INTO conversations (id, created_ms) VALUES (?, ?)`, id.s, now); err != nil {
			return run{}, err
		}
	} else {
		if err := exists(tx, id); err != nil {
			return run{}, err
		}
		var open int
		err := tx.QueryRow(`SELECT count(*) FROM runs WHERE conversation_id = ? AND ended_ms IS NULL`, id.s).Scan(&open)
		if err != nil {
			return run{}, err
		}
		if open != 0 {
			return run{}, fmt.Errorf("conversation %s has an %w", id, ErrUnfinishedRun)
		}
	}

	r := run{question: q.Text, model: q.Model}
	err = tx.QueryRow(`SELECT COALESCE(MAX(ordinal), 0) + 1 FROM runs WHERE conversation_id = ?`, id.s).Scan(&r.ordinal)
	if err != nil {
		return run{}, err
	}
	err = tx.QueryRow(`INSERT INTO runs (conversation_id, ordinal, question, model) VALUES (?, ?, ?, ?) RETURNING id`,
		id.s, r.ordinal, r.question, r.model).Scan(&r.id)
	if err != nil {
		return run{}, err
	}
	if _, err := tx.Exec(`INSERT INTO attempts (run_id, number, started_ms) VALUES (?, 1, ?)`, r.id, now); err != nil {
		return run{}, err
	}
	return r, tx.Commit()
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

// endAttempt records how attempt n ended in one commit. With a zero retryAt
// the run ends with it; otherwise the run stays open, and retryAt is when
// the next attempt may start. Only msg's opaque data is stored: its text is
// already in deltas, and text that never reached deltas was never shown.
func (h *Harness) endAttempt(r run, n int, msg model.Message, failure error, retryAt time.Time) error {
	now := h.now().UnixMilli()
	var why sql.NullString
	if failure != nil {
		why = sql.NullString{String: failure.Error(), Valid: true}
	}
	var at sql.NullInt64
	if !retryAt.IsZero() {
		at = sql.NullInt64{Int64: retryAt.UnixMilli(), Valid: true}
	}

	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for i, p := range msg.Content {
		if t, ok := p.(model.Text); ok && t.Opaque != "" {
			_, err := tx.Exec(`INSERT INTO parts (run_id, attempt_no, part_no, opaque) VALUES (?, ?, ?, ?)`, r.id, n, i, t.Opaque)
			if err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec(`UPDATE attempts SET ended_ms = ?, stop_reason = ?, failure = ?, retry_at_ms = ? WHERE run_id = ? AND number = ?`,
		now, msg.StopReason, why, at, r.id, n)
	if err != nil {
		return err
	}
	if !at.Valid {
		if _, err := tx.Exec(`UPDATE runs SET ended_ms = ?, stop_reason = ? WHERE id = ?`, now, msg.StopReason, r.id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store the end of the answer: %w", err)
	}
	return nil
}

// startAttempt commits the start of attempt n of r.
func (h *Harness) startAttempt(r run, n int) error {
	_, err := h.db.Exec(`INSERT INTO attempts (run_id, number, started_ms) VALUES (?, ?, ?)`, r.id, n, h.now().UnixMilli())
	return err
}

// abortRun ends r as aborted between attempts. Its last attempt keeps the
// failure it ended with, and the retry time it had no longer means anything:
// only an open run is resumed.
func (h *Harness) abortRun(r run) error {
	_, err := h.db.Exec(`UPDATE runs SET ended_ms = ?, stop_reason = 'aborted' WHERE id = ?`, h.now().UnixMilli(), r.id)
	return err
}

// history returns the messages to send for r: every earlier run's question
// and answer, then r's question. A run's answer is its last attempt.
func (h *Harness) history(id ID, r run) ([]model.HistoryMessage, error) {
	type ended struct {
		id       int64
		question string
		model    string
		reason   model.StopReason
		attempt  int
	}
	// Read every row before the next query: the database has one
	// connection, and open rows hold it.
	rows, err := h.db.Query(`
		SELECT id, question, model, stop_reason, (SELECT MAX(number) FROM attempts WHERE run_id = runs.id)
		FROM runs WHERE conversation_id = ? AND ordinal < ? ORDER BY ordinal`, id.s, r.ordinal)
	if err != nil {
		return nil, err
	}
	var earlier []ended
	for rows.Next() {
		var e ended
		if err := rows.Scan(&e.id, &e.question, &e.model, &e.reason, &e.attempt); err != nil {
			rows.Close()
			return nil, err
		}
		earlier = append(earlier, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var msgs []model.HistoryMessage
	for _, e := range earlier {
		answer, err := h.message(e.id, e.attempt, e.model, e.reason)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, model.UserText(e.question), answer)
	}
	return append(msgs, model.UserText(r.question)), nil
}

// message puts together the assistant message of attempt n of run: its text
// from deltas and its opaque data from parts.
func (h *Harness) message(run int64, n int, slug string, reason model.StopReason) (model.Message, error) {
	// Pointers, because a strings.Builder must not be copied once written,
	// and append copies the slice's elements when it grows.
	var texts []*strings.Builder
	var opaque []string
	grow := func(part int) {
		for len(texts) <= part {
			texts = append(texts, new(strings.Builder))
			opaque = append(opaque, "")
		}
	}

	rows, err := h.db.Query(`SELECT part_no, text FROM deltas WHERE run_id = ? AND attempt_no = ? ORDER BY seq`, run, n)
	if err != nil {
		return model.Message{}, err
	}
	for rows.Next() {
		var part int
		var text string
		if err := rows.Scan(&part, &text); err != nil {
			rows.Close()
			return model.Message{}, err
		}
		grow(part)
		texts[part].WriteString(text)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return model.Message{}, err
	}

	rows, err = h.db.Query(`SELECT part_no, opaque FROM parts WHERE run_id = ? AND attempt_no = ?`, run, n)
	if err != nil {
		return model.Message{}, err
	}
	for rows.Next() {
		var part int
		var o string
		if err := rows.Scan(&part, &o); err != nil {
			rows.Close()
			return model.Message{}, err
		}
		grow(part)
		opaque[part] = o
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return model.Message{}, err
	}

	msg := model.Message{Role: model.RoleAssistant, Model: slug, StopReason: reason}
	for i := range texts {
		msg.Content = append(msg.Content, model.Text{Text: texts[i].String(), Opaque: opaque[i]})
	}
	return msg, nil
}

// lastAttempt is the state of an unfinished run's last attempt.
type lastAttempt struct {
	n       int
	ended   bool
	retryAt time.Time // when the next attempt may start, if ended
	failure string    // why it failed, if ended
}

// unfinished returns the conversation's unfinished run and its last attempt.
// found is false when every run has ended.
func (h *Harness) unfinished(id ID) (r run, last lastAttempt, found bool, err error) {
	var ended, retryAt sql.NullInt64
	var failure sql.NullString
	err = h.db.QueryRow(`
		SELECT r.id, r.ordinal, r.question, r.model, a.number, a.ended_ms, a.retry_at_ms, a.failure
		FROM runs r JOIN attempts a ON a.run_id = r.id
		WHERE r.conversation_id = ? AND r.ended_ms IS NULL
		ORDER BY a.number DESC LIMIT 1`, id.s).
		Scan(&r.id, &r.ordinal, &r.question, &r.model, &last.n, &ended, &retryAt, &failure)
	if errors.Is(err, sql.ErrNoRows) {
		return run{}, lastAttempt{}, false, exists(h.db, id)
	}
	if err != nil {
		return run{}, lastAttempt{}, false, err
	}
	last.ended, last.failure = ended.Valid, failure.String
	if last.ended && !retryAt.Valid {
		// endAttempt ends the run in the same commit as such an attempt.
		return run{}, lastAttempt{}, false, fmt.Errorf("run %d of conversation %s is open, but its last attempt ended without a retry", r.ordinal, id)
	}
	last.retryAt = time.UnixMilli(retryAt.Int64)
	return r, last, true, nil
}

// Read returns the conversation's runs with every attempt. It takes no lock,
// so it can read a conversation another process is running. It reads with
// several queries, so a run in progress may show text that arrived between
// them.
func (h *Harness) Read(id ID) (Conversation, error) {
	if err := exists(h.db, id); err != nil {
		return Conversation{}, err
	}
	type stored struct {
		id     int64
		run    Run
		reason sql.NullString
	}
	rows, err := h.db.Query(`SELECT id, question, model, stop_reason FROM runs WHERE conversation_id = ? ORDER BY ordinal`, id.s)
	if err != nil {
		return Conversation{}, err
	}
	var runs []stored
	for rows.Next() {
		var s stored
		var question string
		if err := rows.Scan(&s.id, &question, &s.run.Model, &s.reason); err != nil {
			rows.Close()
			return Conversation{}, err
		}
		s.run.Question = model.UserText(question)
		s.run.StopReason = model.StopReason(s.reason.String)
		runs = append(runs, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Conversation{}, err
	}

	c := Conversation{ID: id}
	for _, s := range runs {
		attempts, err := h.attempts(s.id, s.run.Model)
		if err != nil {
			return Conversation{}, err
		}
		s.run.Attempts = attempts
		c.Runs = append(c.Runs, s.run)
	}
	return c, nil
}

// attempts returns every attempt of run, in order.
func (h *Harness) attempts(run int64, slug string) ([]Attempt, error) {
	type stored struct {
		n       int
		reason  sql.NullString
		failure sql.NullString
	}
	rows, err := h.db.Query(`SELECT number, stop_reason, failure FROM attempts WHERE run_id = ? ORDER BY number`, run)
	if err != nil {
		return nil, err
	}
	var list []stored
	for rows.Next() {
		var s stored
		if err := rows.Scan(&s.n, &s.reason, &s.failure); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var attempts []Attempt
	for _, s := range list {
		msg, err := h.message(run, s.n, slug, model.StopReason(s.reason.String))
		if err != nil {
			return nil, err
		}
		attempts = append(attempts, Attempt{Answer: msg, Failure: s.failure.String})
	}
	return attempts, nil
}
