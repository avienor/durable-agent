package durable

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenCreatesThenReopens(t *testing.T) {
	dir := t.TempDir()
	for i := range 2 {
		h, err := Open(dir, nil)
		if err != nil {
			t.Fatalf("Open #%d: %v", i+1, err)
		}
		if err := h.Close(); err != nil {
			t.Fatalf("Close #%d: %v", i+1, err)
		}
	}
}

// A database Iona did not write, or wrote with another schema, is refused
// rather than misread.
func TestOpenRefusesUnknownDatabase(t *testing.T) {
	tests := []struct {
		name  string
		setup string
		want  string
	}{
		{name: "newer version", setup: "PRAGMA user_version = 2", want: "schema version 2"},
		{name: "foreign tables", setup: "CREATE TABLE notes (body TEXT)", want: "no schema version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := sql.Open("sqlite", filepath.Join(dir, "iona.db"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(tt.setup); err != nil {
				t.Fatal(err)
			}
			db.Close()

			h, err := Open(dir, nil)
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
