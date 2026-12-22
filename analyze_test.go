package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAnalyze(t *testing.T) {
	path := filepath.Join(t.TempDir(), "analyze.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT); CREATE INDEX ib ON t(b); INSERT INTO t VALUES (1,1),(2,1),(3,2),(4,2),(5,3)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ANALYZE t"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "SELECT tbl,ifnull(idx,'NULL'),stat FROM sqlite_stat1 ORDER BY 1,2;")
	if !strings.Contains(out, "t|ib|5 2") || strings.Contains(out, "t|NULL") {
		t.Fatalf("analyze indexed:\n%s", out)
	}
	if _, err := db.Exec("CREATE TABLE n(a INT); INSERT INTO n VALUES(1),(2),(3); ANALYZE n"); err != nil {
		t.Fatal(err)
	}
	out = runSQLite(t, path, "SELECT tbl,ifnull(idx,'NULL'),stat FROM sqlite_stat1 WHERE tbl='n';")
	if !strings.Contains(out, "n|NULL|3") {
		t.Fatalf("analyze plain:\n%s", out)
	}
	if _, err := db.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM sqlite_stat1 WHERE tbl='t';")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1") {
		t.Fatalf("analyze all:\n%s", out)
	}
}
