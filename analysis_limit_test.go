package sqlite

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestAnalysisLimit(t *testing.T) {
	if !oracleAtLeast(t, 3, 54) {
		t.Skip("oracle is older than 3.54")
	}
	path := filepath.Join(t.TempDir(), "al.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT); CREATE INDEX ia ON t(a)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if _, err := tx.ExecArgs("INSERT INTO t VALUES (?,?)", i%100, i%7); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	q := "SELECT ifnull(idx,'NULL'),stat FROM sqlite_stat1 ORDER BY 1"
	for _, limit := range []int{1, 2, 5, 10, 20, 25, 50, 100, 0} {
		if _, err := db.Exec("PRAGMA analysis_limit=" + strconv.Itoa(limit)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("ANALYZE"); err != nil {
			t.Fatal(err)
		}
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		runSQLite(t, path, "PRAGMA analysis_limit="+strconv.Itoa(limit)+"; ANALYZE;")
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got != want {
			t.Fatalf("limit %d:\ngot:\n%s\nwant:\n%s", limit, got, want)
		}
	}
}
