package durable

import (
	"testing"

	"github.com/avienor/iona/internal/model"
)

// BenchmarkDeltaCommit measures one delta's commit, the cost every piece of
// text pays before it is shown. b.TempDir is under $TMPDIR, which is often
// tmpfs, where fsync costs nothing: run with TMPDIR on a real disk.
func BenchmarkDeltaCommit(b *testing.B) {
	for _, sync := range []string{"NORMAL", "FULL"} {
		b.Run(sync, func(b *testing.B) {
			h, err := Open(b.TempDir(), nil, Config{})
			if err != nil {
				b.Fatal(err)
			}
			defer h.Close()
			// The database has one connection, so the pragma holds for
			// every commit below.
			if _, err := h.db.Exec("PRAGMA synchronous = " + sync); err != nil {
				b.Fatal(err)
			}
			r, err := h.accept(newID(), true, Question{Text: "Count to a million.", Model: "gpt-a"})
			if err != nil {
				b.Fatal(err)
			}

			seq := 0
			for b.Loop() {
				seq++
				if err := h.appendDelta(r, 1, seq, model.TextDelta{Text: "12345 "}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
