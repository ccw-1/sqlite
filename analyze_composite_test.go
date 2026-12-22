package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAnalyzeCompositeStats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ac.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT,b INT); CREATE INDEX iab ON t(a,b); INSERT INTO t VALUES (1,1),(1,2),(1,2),(2,1),(2,3)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	q := "SELECT ifnull(idx,'NULL'),stat FROM sqlite_stat1 ORDER BY 1"
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := strings.TrimSpace(runSQLite(t, path, q+";"))
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
