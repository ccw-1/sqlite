package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowFrameOffsetExpressions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "woe.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, v INT); INSERT INTO t VALUES (1,10),(1,20),(2,30),(2,40),(3,50)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT g, v, sum(v) OVER (PARTITION BY g ORDER BY v ROWS BETWEEN 1+1 PRECEDING AND CURRENT ROW) FROM t ORDER BY g,v",
		"SELECT g, v, sum(v) OVER (PARTITION BY g ORDER BY v RANGE BETWEEN 2*5 PRECEDING AND 2*5 FOLLOWING) FROM t ORDER BY g,v",
		"SELECT g, v, count(*) OVER (PARTITION BY g ORDER BY v GROUPS BETWEEN 1 PRECEDING AND 1+1 FOLLOWING) FROM t ORDER BY g,v",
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
