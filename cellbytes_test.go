package sqlite

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestWriteTxCellBytesTracking checks the page byte total that fits() uses
// against the cells actually on the page after inserts, deletes and updates.
func TestWriteTxCellBytesTracking(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "track.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)"); err != nil {
		t.Fatal(err)
	}
	check := func(tx *Tx, when string) {
		t.Helper()
		for pgno, p := range tx.w.parsed {
			if !p.tracked {
				continue
			}
			if got, want := p.used, cellBytes(p.cells); got != want {
				t.Fatalf("%s: page %d used %d, cells %d", when, pgno, got, want)
			}
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 400; i++ {
		if _, err := tx.Insert("t", Int(int64(i+1)), Text(fmt.Sprintf("value-%03d", i)), Int(int64(i))); err != nil {
			t.Fatal(err)
		}
		check(tx, "insert")
	}
	for i := 1; i <= 400; i += 3 {
		if _, err := tx.Exec(fmt.Sprintf("DELETE FROM t WHERE a=%d", i)); err != nil {
			t.Fatal(err)
		}
		check(tx, "delete")
	}
	for i := 2; i <= 400; i += 3 {
		if _, err := tx.Exec(fmt.Sprintf("UPDATE t SET b='x' WHERE a=%d", i)); err != nil {
			t.Fatal(err)
		}
		check(tx, "update short")
	}
	for i := 2; i <= 400; i += 5 {
		if _, err := tx.Exec(fmt.Sprintf("UPDATE t SET b='a much longer replacement value %d' WHERE a=%d", i, i)); err != nil {
			t.Fatal(err)
		}
		check(tx, "update long")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" {
		t.Fatalf("integrity: %s", got)
	}
}
