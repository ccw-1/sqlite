package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowRangeFrames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wr.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(k INT, v INT); INSERT INTO t VALUES (1,10),(2,20),(2,25),(3,30)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT k, sum(v) OVER (ORDER BY k RANGE BETWEEN CURRENT ROW AND CURRENT ROW) FROM t ORDER BY k, v",
		"SELECT k, sum(v) OVER (ORDER BY k RANGE UNBOUNDED PRECEDING) FROM t ORDER BY k, v",
		"SELECT k, sum(v) OVER (ORDER BY k RANGE BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING) FROM t ORDER BY k, v",
		"SELECT k, count(*) OVER (ORDER BY k RANGE BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM t ORDER BY k, v",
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
