package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTempAnalyze(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ta.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := "CREATE TEMP TABLE t(a INT); INSERT INTO t VALUES (1),(2),(2); CREATE TEMP TABLE u(b INT); INSERT INTO u VALUES (5)"
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ANALYZE temp.t"); err != nil {
		t.Fatal(err)
	}
	q := "SELECT tbl,ifnull(idx,'NULL'),stat FROM temp.sqlite_stat1 ORDER BY 1,2"
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := strings.TrimSpace(runSQLite(t, path, setup+"; ANALYZE temp.t; "+q+";"))
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if _, err := db.Exec("ANALYZE temp"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); !strings.Contains(got, "u|NULL|1") || !strings.Contains(got, "t|NULL|3") {
		t.Fatalf("temp analyze all:\n%s", got)
	}
}
