package durable

import (
	"database/sql"
	"fmt"
	"net/url"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// schemaVersion is the version of the layout in schemaV1 to schemaV6. A
// database that states a version openDB does not know was written by
// another Iona, and openDB refuses it rather than misread it.
const schemaVersion = 6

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

// schemaV3 moves a run's question into inputs, so that a run can hold more
// than one user input. An input waits until the run reaches the end of a tool
// round, and then joins it. One the run never reached, because the run ended
// without an answer, is dropped and never sent.
const schemaV3 = `
-- inputs holds every user input. id orders them as they were sent, and
-- AUTOINCREMENT keeps an id a frontend was given from ever naming another
-- input. A joined input sits in history before the run's first turn when
-- after_attempt is NULL, and otherwise after that attempt's tool results.
CREATE TABLE inputs (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id        INTEGER NOT NULL REFERENCES runs(id),
	text          TEXT NOT NULL,
	state         TEXT NOT NULL CHECK (state IN ('waiting', 'joined', 'dropped')),
	after_attempt INTEGER CHECK (after_attempt >= 1),
	CHECK (state = 'joined' OR after_attempt IS NULL),
	FOREIGN KEY (run_id, after_attempt) REFERENCES attempts(run_id, number)
) STRICT;
`

// schemaV4 lets a frontend name an input with a key. A conversation holds
// one input with a given key. A unique index cannot say that, because an
// input reaches its conversation through its run, so accept checks it in
// the commit that stores the input.
const schemaV4 = `
ALTER TABLE inputs ADD COLUMN key TEXT;
CREATE INDEX inputs_by_key ON inputs (key) WHERE key IS NOT NULL;
`

// schemaV5 stores the kind of an attempt's failure, so that a frontend
// reading a failed run can give the advice its RunFailed event would.
const schemaV5 = `
ALTER TABLE attempts ADD COLUMN failure_kind TEXT CHECK (failure_kind IN ('usage_limit'));
`

// schemaV6 stores when the user sent each input, so the model can be told.
// SQLite adds a NOT NULL column only with a default; accept always sets it.
const schemaV6 = `
ALTER TABLE inputs ADD COLUMN sent_ms INTEGER NOT NULL DEFAULT 0;
`

// openDB opens the database at path and creates the schema in an empty one.
// It upgrades an older one only while busy returns nil.
func openDB(path string, busy func() error) (*sql.DB, error) {
	// ADR-0003 explains WAL with synchronous NORMAL. SQLite leaves foreign
	// keys off unless asked. _txlock=immediate takes the write lock at BEGIN,
	// so a second writer waits there (up to busy_timeout) instead of failing
	// halfway through its transaction. url.URL escapes the path, so a '#',
	// '?' or '%' in it stays part of the file's name instead of becoming URI
	// syntax. OmitHost leaves out "//", after which SQLite would read the
	// first part of a relative path as a host.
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

	if err := ensureSchema(db, path, busy); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// ensureSchema creates the schema in an empty database, upgrades one from an
// earlier version, accepts one at schemaVersion, and refuses anything else.
// It runs in one transaction, so two processes opening a database at once
// create or upgrade it once, and a failed upgrade leaves it as it was. It
// upgrades only while busy returns nil, because an older Iona still running
// a conversation would go on writing the old layout.
func ensureSchema(db *sql.DB, path string, busy func() error) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer tx.Rollback() // a no-op after Commit

	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read the schema version of %s: %w", path, err)
	}
	switch {
	case version == schemaVersion:
		return nil
	case version >= 1 && version < schemaVersion:
		if err := busy(); err != nil {
			return fmt.Errorf("upgrade %s: %w", path, err)
		}
		if err := upgrade(tx, version); err != nil {
			return fmt.Errorf("upgrade %s: %w", path, err)
		}
		return tx.Commit()
	case version != 0:
		return fmt.Errorf("%s has schema version %d, and this iona knows only version %d", path, version, schemaVersion)
	}

	// Version 0 is SQLite's default, so only an empty database is new.
	var objects int
	if err := tx.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&objects); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if objects != 0 {
		return fmt.Errorf("%s holds tables but no schema version, so Iona did not write it", path)
	}
	if _, err := tx.Exec(schemaV1); err != nil {
		return fmt.Errorf("create the schema in %s: %w", path, err)
	}
	if err := upgrade(tx, 1); err != nil {
		return fmt.Errorf("create the schema in %s: %w", path, err)
	}
	return tx.Commit()
}

// upgrades[v-1] takes a database from version v to version v+1.
var upgrades = []func(*sql.Tx) error{upgradeToV2, upgradeToV3, upgradeToV4, upgradeToV5, upgradeToV6}

// upgrade takes a database from version from to schemaVersion, one version
// at a time.
func upgrade(tx *sql.Tx, from int) error {
	for v := from; v < schemaVersion; v++ {
		if err := upgrades[v-1](tx); err != nil {
			return fmt.Errorf("to schema version %d: %w", v+1, err)
		}
	}
	_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)) // a pragma takes no parameters
	return err
}

// upgradeToV2 adds schemaV2. A run from version 1 had no turn limit and was
// never stopped by an abort mark.
func upgradeToV2(tx *sql.Tx) error {
	if _, err := tx.Exec(schemaV2); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO run_control (run_id, max_turns) SELECT id, 0 FROM runs`)
	return err
}

// upgradeToV3 adds schemaV3. Each run's question becomes its first input,
// joined before its first turn, and runs.question goes. Ordering by run keeps
// the inputs' ids in the order the questions were asked.
func upgradeToV3(tx *sql.Tx) error {
	for _, q := range []string{
		schemaV3,
		`INSERT INTO inputs (run_id, text, state) SELECT id, question, 'joined' FROM runs ORDER BY id`,
		`ALTER TABLE runs DROP COLUMN question`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// upgradeToV4 adds schemaV4. No input stored before it has a key.
func upgradeToV4(tx *sql.Tx) error {
	_, err := tx.Exec(schemaV4)
	return err
}

// upgradeToV5 adds schemaV5. An attempt that failed before it has no kind,
// so its failure reads as FailureOther.
func upgradeToV5(tx *sql.Tx) error {
	_, err := tx.Exec(schemaV5)
	return err
}

// upgradeToV6 adds schemaV6. An input stored before it gets the start of its
// run's first attempt. That is when an input that started its run was sent,
// and at most a run's length off for one that waited on a run.
func upgradeToV6(tx *sql.Tx) error {
	for _, q := range []string{
		schemaV6,
		`UPDATE inputs SET sent_ms = (SELECT started_ms FROM attempts WHERE run_id = inputs.run_id AND number = 1)`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}
