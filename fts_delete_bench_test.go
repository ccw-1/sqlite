package sqlite

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// One delete and one re-insert per iteration on a full text table. With
// FTS_NO_DROP=1 the delete rebuilds the inverted index instead of rewriting the
// postings, which is the A/B for the two paths.
func BenchmarkFTSDeleteOne(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "d.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	if os.Getenv("FTS_NO_DROP") != "" {
		db.ftsPostingsDrop = false
	}
	defer db.Close()
	if _, err := db.Exec("CREATE VIRTUAL TABLE ft USING fts5(body)"); err != nil {
		b.Fatal(err)
	}
	const docs = 3000
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO ft(body) VALUES(?)")
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < docs; i++ {
		if _, err := st.Exec(fmt.Sprintf("document %d alpha beta gamma delta epsilon zeta", i)); err != nil {
			b.Fatal(err)
		}
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Delete one document and put it back, so the table stays the same size.
		if _, err := db.Exec(fmt.Sprintf("DELETE FROM ft WHERE rowid = %d", i+1)); err != nil {
			b.Fatal(err)
		}
		if _, err := db.ExecArgs("INSERT INTO ft(rowid, body) VALUES(?,?)", int64(i+1), "document alpha beta gamma delta epsilon zeta"); err != nil {
			b.Fatal(err)
		}
	}
}
