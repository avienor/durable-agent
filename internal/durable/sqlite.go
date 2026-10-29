package durable

import (
	"database/sql"
	"fmt"
	"net/url"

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
	abort_requested_ms INTEGER,
	failure            TEXT -- why the run ended with error, when no attempt says, such as the turn limit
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
