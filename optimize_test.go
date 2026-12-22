package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPragmaOptimize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opt.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); CREATE INDEX i ON t(a); INSERT INTO t VALUES (1),(2),(3); CREATE TABLE u(b INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("PRAGMA optimize"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT tbl,idx,stat FROM sqlite_stat1 ORDER BY tbl,idx")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := strings.TrimSpace(runSQLite(t, path, "PRAGMA optimize; SELECT tbl,idx,stat FROM sqlite_stat1 ORDER BY tbl,idx;"))
	if got != want {
		t.Fatalf("stat1:\ngot:\n%s\nwant:\n%s", got, want)
	}
	before := got
	if _, err := db.Exec("PRAGMA optimize"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT tbl,idx,stat FROM sqlite_stat1 ORDER BY tbl,idx")
	if err != nil {
		t.Fatal(err)
	}
	if after := strings.TrimSpace(rowsText(collect(t, rows))); after != before {
		t.Fatalf("second optimize changed stats:\n%s\n%s", before, after)
	}
}
