// Package durable runs conversations with the model and stores them, so that
// a crash loses nothing the user has seen. Every change is a commit, and a
// caller is given text only after the commit that holds it.
package durable

import (
	"context"
	"database/sql"
	"path/filepath"

	"github.com/avienor/iona/internal/model"
)

// Model is the part of model.Client the harness uses. Tests pass a fake.
type Model interface {
	Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error)
}

// Harness keeps conversations in a directory, normally ~/.iona:
//
//	iona.db          conversations, runs, attempts and their text
//	locks/<id>.lock  held while a process runs that conversation
type Harness struct {
	db    *sql.DB
	dir   string
	model Model
}

// Open opens the database in dir, creating it on first use, and asks m for
// answers. Open does not call m, so a harness that only reads needs no
// sign-in.
func Open(dir string, m Model) (*Harness, error) {
	db, err := openDB(filepath.Join(dir, "iona.db"))
	if err != nil {
		return nil, err
	}
	return &Harness{db: db, dir: dir, model: m}, nil
}

// Close closes the database. Call it after every other call has returned.
func (h *Harness) Close() error {
	return h.db.Close()
}
