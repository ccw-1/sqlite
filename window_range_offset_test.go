package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowRangeOffsets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wro.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(k INT, v INT); INSERT INTO t VALUES (1,10),(2,20),(3,30),(5,50)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT k, sum(v) OVER (ORDER BY k RANGE BETWEEN 1 PRECEDING AND CURRENT ROW) FROM t ORDER BY k",
		"SELECT k, sum(v) OVER (ORDER BY k RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM t ORDER BY k",
		"SELECT k, sum(v) OVER (ORDER BY k RANGE 2 PRECEDING) FROM t ORDER BY k",
		"SELECT k, sum(v) OVER (ORDER BY k DESC RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM t ORDER BY k",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
