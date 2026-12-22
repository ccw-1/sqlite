package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateOrFailRollback(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "uof.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reset := func() {
		t.Helper()
		if _, err := db.Exec("DROP TABLE IF EXISTS t; CREATE TABLE t(a INT UNIQUE); INSERT INTO t VALUES (1),(3),(4)"); err != nil {
			t.Fatal(err)
		}
	}
	reset()
	stmt := "UPDATE OR FAIL t SET a = CASE WHEN a=1 THEN 2 WHEN a=3 THEN 4 ELSE a END"
	if _, err := db.Exec(stmt); err == nil {
		t.Fatal("OR FAIL accepted duplicate")
	}
	if got := rowsA(t, db); got != "2,3,4" {
		t.Fatalf("OR FAIL rows %q", got)
	}
	stmt = "UPDATE OR ROLLBACK t SET a = CASE WHEN a=2 THEN 3 ELSE a END"
	if _, err := db.Exec(stmt); err == nil {
		t.Fatal("OR ROLLBACK accepted duplicate")
	}
	if got := rowsA(t, db); got != "2,3,4" {
		t.Fatalf("OR ROLLBACK rows %q", got)
	}
	reset()
	if _, err := db.Exec("BEGIN; UPDATE t SET a=5 WHERE a=1; UPDATE OR FAIL t SET a = CASE WHEN a=3 THEN 4 ELSE a END"); err == nil {
		t.Fatal("transaction OR FAIL accepted duplicate")
	}
	if got := rowsA(t, db); got != "3,4,5" {
		t.Fatalf("transaction OR FAIL rows %q", got)
	}
	db.Exec("ROLLBACK")
	reset()
	if _, err := db.Exec("BEGIN; UPDATE t SET a=5 WHERE a=1; UPDATE OR ROLLBACK t SET a = CASE WHEN a=3 THEN 4 ELSE a END"); err == nil {
		t.Fatal("transaction OR ROLLBACK accepted duplicate")
	}
	if got := rowsA(t, db); got != "1,3,4" {
		t.Fatalf("transaction OR ROLLBACK rows %q", got)
	}
}

func rowsA(t *testing.T, db *DB) string {
	t.Helper()
	rows, err := db.Query("SELECT a FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(strings.TrimSpace(rowsText(collect(t, rows))), "\n", ",")
}
