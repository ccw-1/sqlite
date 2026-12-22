package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowOverGroupBy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wg2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, v INT); INSERT INTO t VALUES (1,10),(1,20),(2,30),(3,40)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT g, sum(v), sum(sum(v)) OVER (ORDER BY g) FROM t GROUP BY g ORDER BY g",
		"SELECT g, sum(v), row_number() OVER (ORDER BY sum(v) DESC, g) FROM t GROUP BY g ORDER BY g",
		"SELECT g, sum(v), rank() OVER (ORDER BY sum(v), g) FROM t GROUP BY g ORDER BY g",
		"SELECT g, sum(v), sum(sum(v)) OVER () FROM t GROUP BY g HAVING sum(v)>20 ORDER BY g",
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
