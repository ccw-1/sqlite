package sqlite

import (
	"path/filepath"
	"testing"
)

// Appending rows to a table must copy each cell a bounded number of times. A
// page rewrite that copied every cell on every insert would copy quadratic
// bytes: a leaf holding 100 cells would copy them 100 times over.
func TestPageWriteCopiesOnlyNewCells(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "c.db"), Options{PageSize: 4096})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	const rows = 500
	const payload = 20
	before := pageCopyBytes
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t VALUES(NULL, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < rows; i++ {
		if _, err := st.Exec("01234567890123456789"); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	copied := pageCopyBytes - before
	// One cell is about payload + a few bytes of header and rowid.
	cellBytes := int64(rows * (payload + 10))
	if copied > 6*cellBytes {
		t.Fatalf("storing %d rows copied %d cell bytes, more than 6 x %d", rows, copied, cellBytes)
	}
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "500" && got != "500\n" {
		t.Fatalf("rows: %q", got)
	}
	// The cells are readable and in rowid order.
	if got := queryText(t, db, "SELECT b FROM t WHERE a = 250"); got != "01234567890123456789" && got != "01234567890123456789\n" {
		t.Fatalf("row 250: %q", got)
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
		t.Fatalf("integrity: %q", got)
	}
}
