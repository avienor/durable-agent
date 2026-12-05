package durable

import (
	"database/sql"
	"fmt"
	"net/url"

	_ "modernc.org/sqlite"
)

const schemaVersion = 9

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
	failure     TEXT,
	retry_at_ms INTEGER,
	PRIMARY KEY (run_id, number),
	CHECK ((ended_ms IS NULL) = (stop_reason IS NULL)),
	CHECK ((stop_reason = 'stop') = (failure IS NULL) OR ended_ms IS NULL)
) STRICT;

CREATE UNIQUE INDEX one_unfinished_attempt ON attempts (run_id) WHERE ended_ms IS NULL;

CREATE TABLE deltas (
	run_id     INTEGER NOT NULL,
	attempt_no INTEGER NOT NULL,
	seq        INTEGER NOT NULL CHECK (seq >= 1),
	part_no    INTEGER NOT NULL CHECK (part_no >= 0),
	text       TEXT NOT NULL,
	PRIMARY KEY (run_id, attempt_no, seq),
	FOREIGN KEY (run_id, attempt_no) REFERENCES attempts(run_id, number)
) STRICT;

-- parts holds the opaque data OpenAI needs back
CREATE TABLE parts (
	run_id     INTEGER NOT NULL,
	attempt_no INTEGER NOT NULL,
	part_no    INTEGER NOT NULL CHECK (part_no >= 0),
	opaque     TEXT NOT NULL,
	PRIMARY KEY (run_id, attempt_no, part_no),
	FOREIGN KEY (run_id, attempt_no) REFERENCES attempts(run_id, number)
) STRICT;
`

const schemaV2 = `
CREATE TABLE workdirs (
	conversation_id TEXT PRIMARY KEY REFERENCES conversations(id),
	dir             TEXT NOT NULL
) STRICT;

CREATE TABLE run_control (
	run_id             INTEGER PRIMARY KEY REFERENCES runs(id),
	max_turns          INTEGER NOT NULL CHECK (max_turns >= 0),
	abort_requested_ms INTEGER,
	failure            TEXT
) STRICT;

CREATE TABLE tool_calls (
	run_id     INTEGER NOT NULL,
	attempt_no INTEGER NOT NULL,
	part_no    INTEGER NOT NULL CHECK (part_no >= 0),
	call_id    TEXT NOT NULL,
	name       TEXT NOT NULL,
	arguments  TEXT NOT NULL,
	opaque     TEXT NOT NULL,
	result     TEXT,
	is_error   INTEGER CHECK (is_error IN (0, 1)),
	PRIMARY KEY (run_id, attempt_no, part_no),
	FOREIGN KEY (run_id, attempt_no) REFERENCES attempts(run_id, number),
	CHECK ((result IS NULL) = (is_error IS NULL))
) STRICT;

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

const schemaV3 = `
-- AUTOINCREMENT keeps an id a frontend was given from ever naming another
-- input.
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

// A conversation holds one input with a given key. A unique index cannot say
// that, because an input reaches its conversation through its run.
const schemaV4 = `
ALTER TABLE inputs ADD COLUMN key TEXT;
CREATE INDEX inputs_by_key ON inputs (key) WHERE key IS NOT NULL;
`

const schemaV5 = `
ALTER TABLE attempts ADD COLUMN failure_kind TEXT CHECK (failure_kind IN ('usage_limit'));
`

// SQLite adds a NOT NULL column only with a default.
const schemaV6 = `
ALTER TABLE inputs ADD COLUMN sent_ms INTEGER NOT NULL DEFAULT 0;
`

// Zero tokens means the server reported none, as in model.Usage.
const schemaV7 = `
ALTER TABLE attempts ADD COLUMN input_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE attempts ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0;
`

// An attempt with a compaction asks for a summary instead of a turn: the
// attempt numbered compaction opened it and holds its row. reason lists the
// later triggers too, since SQLite cannot change a CHECK in place.
const schemaV8 = `
ALTER TABLE inputs ADD COLUMN compact INTEGER NOT NULL DEFAULT 0 CHECK (compact IN (0, 1));
ALTER TABLE attempts ADD COLUMN compaction INTEGER CHECK (compaction >= 1);

-- kept_run and kept_after name the first turn sent as it is: the one that
-- starts with the inputs joined after attempt kept_after of kept_run, 0
-- being the run's start. budget is the estimated tokens the conversation
-- in the summary request may take, 0 being no limit. A partial summary
-- covers only the oldest turns that fit the budget, and another compaction
-- follows it for the rest.
CREATE TABLE compactions (
	run_id     INTEGER NOT NULL,
	attempt_no INTEGER NOT NULL,
	reason     TEXT NOT NULL CHECK (reason IN ('manual', 'threshold', 'overflow')),
	focus      TEXT NOT NULL,
	kept_run   INTEGER NOT NULL REFERENCES runs(id),
	kept_after INTEGER NOT NULL CHECK (kept_after >= 0),
	budget     INTEGER NOT NULL CHECK (budget >= 0),
	partial    INTEGER NOT NULL CHECK (partial IN (0, 1)),
	PRIMARY KEY (run_id, attempt_no),
	FOREIGN KEY (run_id, attempt_no) REFERENCES attempts(run_id, number)
) STRICT;
`

// An empty effort leaves the choice to the server, as model.Effort does.
const schemaV9 = `
ALTER TABLE runs ADD COLUMN effort TEXT NOT NULL DEFAULT '';
`

func openDB(path string, busy func() error) (*sql.DB, error) {
	// SQLite leaves foreign keys off unless asked. _txlock=immediate takes the
	// write lock at BEGIN, so a second writer waits there (up to busy_timeout)
	// instead of failing halfway through its transaction. url.URL escapes the
	// path, so a '#', '?' or '%' in it stays part of the file's name instead
	// of becoming URI syntax. OmitHost leaves out "//", after which SQLite
	// would read the first part of a relative path as a host.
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
	db.SetMaxOpenConns(1)

	if err := ensureSchema(db, path, busy); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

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
		return fmt.Errorf("%s has schema version %d, and this durable-agent knows only version %d", path, version, schemaVersion)
	}

	// Version 0 is SQLite's default, so only an empty database is new.
	var objects int
	if err := tx.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&objects); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if objects != 0 {
		return fmt.Errorf("%s holds tables but no schema version, so durable-agent did not write it", path)
	}
	if _, err := tx.Exec(schemaV1); err != nil {
		return fmt.Errorf("create the schema in %s: %w", path, err)
	}
	if err := upgrade(tx, 1); err != nil {
		return fmt.Errorf("create the schema in %s: %w", path, err)
	}
	return tx.Commit()
}

var upgrades = []func(*sql.Tx) error{upgradeToV2, upgradeToV3, upgradeToV4, upgradeToV5, upgradeToV6, upgradeToV7, upgradeToV8, upgradeToV9}

func upgrade(tx *sql.Tx, from int) error {
	for v := from; v < schemaVersion; v++ {
		if err := upgrades[v-1](tx); err != nil {
			return fmt.Errorf("to schema version %d: %w", v+1, err)
		}
	}
	_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)) // a pragma takes no parameters
	return err
}

func upgradeToV2(tx *sql.Tx) error {
	if _, err := tx.Exec(schemaV2); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO run_control (run_id, max_turns) SELECT id, 0 FROM runs`)
	return err
}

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

func upgradeToV4(tx *sql.Tx) error {
	_, err := tx.Exec(schemaV4)
	return err
}

func upgradeToV5(tx *sql.Tx) error {
	_, err := tx.Exec(schemaV5)
	return err
}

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

func upgradeToV7(tx *sql.Tx) error {
	_, err := tx.Exec(schemaV7)
	return err
}

func upgradeToV8(tx *sql.Tx) error {
	_, err := tx.Exec(schemaV8)
	return err
}

func upgradeToV9(tx *sql.Tx) error {
	_, err := tx.Exec(schemaV9)
	return err
}
