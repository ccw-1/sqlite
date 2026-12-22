package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestInsertOrFailRollback(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "orf.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT UNIQUE)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT OR FAIL INTO t VALUES (1),(1),(2)"); err == nil {
		t.Fatal("OR FAIL accepted duplicate")
	}
	if got := countRows(t, db); got != "1" {
		t.Fatalf("OR FAIL kept %q", got)
	}
	if _, err := db.Exec("INSERT OR ROLLBACK INTO t VALUES (2),(2),(3)"); err == nil {
		t.Fatal("OR ROLLBACK accepted duplicate")
	}
	if got := countRows(t, db); got != "1" {
		t.Fatalf("OR ROLLBACK kept %q", got)
	}
	if _, err := db.Exec("BEGIN; INSERT INTO t VALUES (4); INSERT OR FAIL INTO t VALUES (5),(5)"); err == nil {
		t.Fatal("transaction OR FAIL accepted duplicate")
	}
	if got := countRows(t, db); got != "1,4,5" {
		t.Fatalf("transaction OR FAIL rows %q", got)
	}
	if _, err := db.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN; INSERT INTO t VALUES (6); INSERT OR ROLLBACK INTO t VALUES (7),(7)"); err == nil {
		t.Fatal("transaction OR ROLLBACK accepted duplicate")
	}
	if _, err := db.Exec("COMMIT"); err == nil {
		// SQLite has already rolled back, so COMMIT must report no transaction.
	} else if !strings.Contains(err.Error(), "no transaction") {
		t.Fatalf("commit error %v", err)
	}
	if got := countRows(t, db); got != "1" {
		t.Fatalf("transaction OR ROLLBACK rows %q", got)
	}
}

func countRows(t *testing.T, db *DB) string {
	t.Helper()
	rows, err := db.Query("SELECT a FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(rowsText(collect(t, rows))), "\n")
	return strings.Join(lines, ",")
}
