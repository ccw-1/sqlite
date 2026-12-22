package sqlite

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestFTSRebuildShrinksItsBatch packs with a page size far below the doclist
// lengths, so a batch cannot describe its terms on one page. The rebuild must
// pack fewer documents at a time and still write an index every document is found
// in, which is what the C library does with its own page-sized writer.
func TestFTSRebuildShrinksItsBatch(t *testing.T) {
	old := fts5PageSize
	fts5PageSize = 96
	defer func() { fts5PageSize = old }()

	path := filepath.Join(t.TempDir(), "ps.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE VIRTUAL TABLE ft USING fts5(a)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO ft(a) VALUES(?)")
	if err != nil {
		t.Fatal(err)
	}
	const docs = 300
	for i := 0; i < docs; i++ {
		if _, err := st.Exec("alpha"); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO ft(ft) VALUES('rebuild')"); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'alpha'")); got != fmt.Sprint(docs) {
		t.Fatalf("count = %q, want %d", got, docs)
	}
	db.Close()
	if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM ft WHERE ft MATCH 'alpha';"); got != fmt.Sprintf("ok\n%d\n", docs) {
		t.Fatalf("C answered %q", got)
	}
}
