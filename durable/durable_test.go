package durable

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/avienor/durable-agent/model"
)

func TestOpenCreatesThenReopens(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home", ".durable-agent")
	for i := range 2 {
		h, err := Open(dir, nil, Config{})
		if err != nil {
			t.Fatalf("Open #%d: %v", i+1, err)
		}
		if err := h.Close(); err != nil {
			t.Fatalf("Close #%d: %v", i+1, err)
		}
	}
}

func TestOpenKeepsDatabaseInDir(t *testing.T) {
	t.Chdir(t.TempDir())
	base := t.TempDir()
	for _, dir := range []string{
		filepath.Join(base, "a#one"),
		filepath.Join(base, "a?one"),
		filepath.Join(base, "a%23one"),
		"relative",
	} {
		h, err := Open(dir, nil, Config{})
		if err != nil {
			t.Fatalf("Open(%q): %v", dir, err)
		}
		h.Close()
		if _, err := os.Stat(filepath.Join(dir, "conversations.db")); err != nil {
			t.Errorf("Open(%q) did not put the database in it: %v", dir, err)
		}
	}
}

func TestOpenRefusesUnknownDatabase(t *testing.T) {
	tests := []struct {
		name  string
		setup string
		want  string
	}{
		{name: "newer version", setup: fmt.Sprintf("PRAGMA user_version = %d", schemaVersion+1), want: fmt.Sprintf("schema version %d", schemaVersion+1)},
		{name: "foreign tables", setup: "CREATE TABLE notes (body TEXT)", want: "no schema version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := sql.Open("sqlite", filepath.Join(dir, "conversations.db"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(tt.setup); err != nil {
				t.Fatal(err)
			}
			db.Close()

			h, err := Open(dir, nil, Config{})
			if err == nil {
				h.Close()
				t.Fatal("Open succeeded, want it to refuse the database")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestOpenUpgrades(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	v1 := []string{
		schemaV1,
		`INSERT INTO conversations (id, created_ms) VALUES ('` + id + `', 1)`,
		`INSERT INTO runs (id, conversation_id, ordinal, question, model, ended_ms, stop_reason) VALUES (7, '` + id + `', 1, 'Hi?', 'gpt-a', 3, 'stop')`,
		`INSERT INTO attempts (run_id, number, started_ms, ended_ms, stop_reason) VALUES (7, 1, 2, 3, 'stop')`,
		`INSERT INTO deltas (run_id, attempt_no, seq, part_no, text) VALUES (7, 1, 1, 0, 'Hello')`,
	}
	tests := []struct {
		name  string
		setup []string
	}{
		{name: "version 1", setup: append(slices.Clone(v1), "PRAGMA user_version = 1")},
		{name: "version 2", setup: append(slices.Clone(v1),
			schemaV2,
			`INSERT INTO run_control (run_id, max_turns) VALUES (7, 0)`,
			"PRAGMA user_version = 2")},
		{name: "version 3", setup: append(slices.Clone(v1),
			schemaV2,
			`INSERT INTO run_control (run_id, max_turns) VALUES (7, 0)`,
			schemaV3,
			`INSERT INTO inputs (run_id, text, state) VALUES (7, 'Hi?', 'joined')`,
			`ALTER TABLE runs DROP COLUMN question`,
			"PRAGMA user_version = 3")},
		{name: "version 4", setup: append(slices.Clone(v1),
			schemaV2,
			`INSERT INTO run_control (run_id, max_turns) VALUES (7, 0)`,
			schemaV3,
			`INSERT INTO inputs (run_id, text, state) VALUES (7, 'Hi?', 'joined')`,
			`ALTER TABLE runs DROP COLUMN question`,
			schemaV4,
			"PRAGMA user_version = 4")},
		{name: "version 5", setup: append(slices.Clone(v1),
			schemaV2,
			`INSERT INTO run_control (run_id, max_turns) VALUES (7, 0)`,
			schemaV3,
			`INSERT INTO inputs (run_id, text, state) VALUES (7, 'Hi?', 'joined')`,
			`ALTER TABLE runs DROP COLUMN question`,
			schemaV4,
			schemaV5,
			"PRAGMA user_version = 5")},
		{name: "version 6", setup: append(slices.Clone(v1),
			schemaV2,
			`INSERT INTO run_control (run_id, max_turns) VALUES (7, 0)`,
			schemaV3,
			`INSERT INTO inputs (run_id, text, state) VALUES (7, 'Hi?', 'joined')`,
			`ALTER TABLE runs DROP COLUMN question`,
			schemaV4,
			schemaV5,
			schemaV6,
			`UPDATE inputs SET sent_ms = 2`,
			"PRAGMA user_version = 6")},
		{name: "version 7", setup: append(slices.Clone(v1),
			schemaV2,
			`INSERT INTO run_control (run_id, max_turns) VALUES (7, 0)`,
			schemaV3,
			`INSERT INTO inputs (run_id, text, state) VALUES (7, 'Hi?', 'joined')`,
			`ALTER TABLE runs DROP COLUMN question`,
			schemaV4,
			schemaV5,
			schemaV6,
			`UPDATE inputs SET sent_ms = 2`,
			schemaV7,
			"PRAGMA user_version = 7")},
		{name: "version 8", setup: append(slices.Clone(v1),
			schemaV2,
			`INSERT INTO run_control (run_id, max_turns) VALUES (7, 0)`,
			schemaV3,
			`INSERT INTO inputs (run_id, text, state) VALUES (7, 'Hi?', 'joined')`,
			`ALTER TABLE runs DROP COLUMN question`,
			schemaV4,
			schemaV5,
			schemaV6,
			`UPDATE inputs SET sent_ms = 2`,
			schemaV7,
			schemaV8,
			"PRAGMA user_version = 8")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := sql.Open("sqlite", filepath.Join(dir, "conversations.db"))
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range tt.setup {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			db.Close()

			m := &fakeModel{replies: []fakeReply{{deltas: []model.TextDelta{text(0, "Hi again")}}}}
			h, err := Open(dir, m, Config{})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			var version, maxTurns, questions int
			if err := h.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
				t.Errorf("schema version = %d, %v; want %d", version, err, schemaVersion)
			}
			if err := h.db.QueryRow("SELECT max_turns FROM run_control WHERE run_id = 7").Scan(&maxTurns); err != nil || maxTurns != 0 {
				t.Errorf("run_control of the old run: max_turns %d, %v; want a row with no limit", maxTurns, err)
			}
			if err := h.db.QueryRow("SELECT count(*) FROM pragma_table_info('runs') WHERE name = 'question'").Scan(&questions); err != nil || questions != 0 {
				t.Errorf("runs.question: %d columns, %v; want it gone", questions, err)
			}

			pid, _ := ParseID(id)
			c, err := h.Read(pid, Window{})
			if err != nil {
				t.Fatal(err)
			}
			first := c.Runs[0].Turns[0]
			if want := []Input{{Text: "Hi?", Sent: time.UnixMilli(2)}}; !reflect.DeepEqual(first.Inputs, want) {
				t.Errorf("old run's inputs = %+v, want %+v", first.Inputs, want)
			}
			if answer, ok := c.Runs[0].Answer(); !ok || answer.Text() != "Hello" {
				t.Errorf("old answer = %q, %v; want %q", answer.Text(), ok, "Hello")
			}
			if got := c.Runs[0].Effort; got != "" {
				t.Errorf("old run's effort = %q, want none", got)
			}

			ask(t, h, pid, "", "Again?")
			want := []model.HistoryMessage{
				model.UserText("Hi?"),
				assistant("gpt-a", model.Stop, model.Text{Text: "Hello"}),
				model.UserText("Again?"),
			}
			if got := withoutSent(m.requests[0].Messages); !reflect.DeepEqual(got, want) {
				t.Errorf("follow-up sent %+v,\nwant %+v", got, want)
			}
			if got := m.requests[0].Effort; got != "" {
				t.Errorf("follow-up asked at %q, want the server's choice", got)
			}
		})
	}
}

func TestOpenRefusesUpgradeWhileConversationRuns(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "conversations.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{schemaV1, schemaV2, schemaV3, `ALTER TABLE runs DROP COLUMN question`, schemaV4, schemaV5, "PRAGMA user_version = 5"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	if err := os.MkdirAll(filepath.Join(dir, "locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	old, err := os.Create(filepath.Join(dir, "locks", "0123456789abcdef0123456789abcdef.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(old.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	if h, err := Open(dir, nil, Config{}); !errors.Is(err, ErrBusy) {
		if err == nil {
			h.Close()
		}
		t.Fatalf("Open while the old process runs = %v, want an error matching ErrBusy", err)
	}
	old.Close()
	h, err := Open(dir, nil, Config{})
	if err != nil {
		t.Fatalf("Open after the old process stopped: %v", err)
	}
	defer h.Close()
	var version int
	if err := h.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Errorf("schema version = %d, %v; want %d", version, err, schemaVersion)
	}
}
