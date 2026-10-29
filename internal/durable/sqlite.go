package durable

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// schemaVersion is the version of the layout in schema. A database that
// states another version was written by another Iona, and openDB refuses it
// rather than misread it.
const schemaVersion = 1

// schema stores each piece of state once. A run's messages are not stored as
// messages: the question is a run's column, and the answer is put together
// from the run's last attempt.
//
// A row whose ended_ms is NULL is unfinished. The partial indexes allow one
// unfinished run per conversation and one unfinished attempt per run.
const schema = `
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

// openDB opens the database at path and creates the schema in an empty one.
func openDB(path string) (*sql.DB, error) {
	// WAL lets iona show read while another process writes. SQLite leaves
	// foreign keys off unless asked. _txlock=immediate takes the write lock
	// at BEGIN, so a second writer waits there (up to busy_timeout) instead
	// of failing halfway through its transaction.
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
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

// ensureSchema creates the schema in an empty database, accepts one at
// schemaVersion, and refuses anything else. It runs in one transaction, so
// two processes opening a new database at once create the schema once.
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

	if _, err := tx.Exec(schema); err != nil {
		return fmt.Errorf("create the schema in %s: %w", path, err)
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("set the schema version of %s: %w", path, err)
	}
	return tx.Commit()
}
