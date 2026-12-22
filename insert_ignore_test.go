package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestInsertOrIgnore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ignore.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT NOT NULL UNIQUE)"); err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec("INSERT OR IGNORE INTO t VALUES (1,'one'),(1,'dup'),(2,'two'),(3,NULL)")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 2 {
		t.Fatalf("rows affected %d, want 2", res.RowsAffected)
	}
	res, err = db.Exec("INSERT OR IGNORE INTO t VALUES (2,'two'),(4,'four')")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 1 {
		t.Fatalf("rows affected %d, want 1", res.RowsAffected)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|one") || !strings.Contains(out, "2|two") || !strings.Contains(out, "4|four") || strings.Contains(out, "dup") {
		t.Fatalf("insert or ignore:\n%s", out)
	}
	if _, err := db.Exec("INSERT OR ABORT INTO t VALUES (5,'five')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT OR REPLACE INTO t VALUES (5,'five')"); err != nil {
		t.Fatalf("INSERT OR REPLACE: %v", err)
	}
}
