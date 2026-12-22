package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAggregateFilter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "filter.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, v INT); INSERT INTO t VALUES (1,10),(1,20),(2,5),(2,NULL),(2,7)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT count(*) FILTER (WHERE v > 5) FROM t",
		"SELECT sum(v) FILTER (WHERE v > 5), round(avg(v) FILTER (WHERE v > 5),6) FROM t",
		"SELECT g, count(*) FILTER (WHERE v > 5), group_concat(v, '-') FILTER (WHERE v IS NOT NULL) FROM t GROUP BY g ORDER BY g",
		"SELECT count(*) FILTER (WHERE v > 5) OVER () FROM t",
		"SELECT g, sum(v) FILTER (WHERE v > 5) OVER (PARTITION BY g) FROM t ORDER BY g, v",
		"SELECT min(v) FILTER (WHERE v > 100) FROM t",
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
	if _, err := db.Query("SELECT count(*) FILTER v > 5 FROM t"); err == nil {
		t.Fatal("bad FILTER syntax accepted")
	}
}
