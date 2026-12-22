package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestReservedBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "res.db")
	db, err := Create(path, Options{Reserved: 16})
	if err != nil {
		t.Fatal(err)
	}
	if db.Header().Reserved != 16 {
		t.Fatalf("header reserved: %d", db.Header().Reserved)
	}
	if db.UsableSize() != db.PageSize()-16 {
		t.Fatalf("usable: %d", db.UsableSize())
	}
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1),(2)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1\n2" {
		t.Fatalf("rows: %q", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2") {
		t.Fatalf("C SQLite: %s", out)
	}
	if _, err := Create(filepath.Join(t.TempDir(), "bad.db"), Options{Reserved: 5000}); err == nil {
		t.Fatal("oversized reserved bytes accepted")
	}
}
