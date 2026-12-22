package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowOverJoin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wj.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, k INT); CREATE TABLE u(g INT, v INT); INSERT INTO t VALUES (1,1),(2,2); INSERT INTO u VALUES (1,10),(1,20),(2,30)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT t.k, u.v, sum(u.v) OVER (PARTITION BY t.k ORDER BY u.v) FROM t JOIN u ON t.g=u.g ORDER BY t.k,u.v",
		"SELECT t.k, u.v, row_number() OVER (ORDER BY u.v) FROM t JOIN u ON t.g=u.g ORDER BY u.v",
		"SELECT x.k, sum(u.v) OVER (ORDER BY u.v) FROM (SELECT g,k FROM t) x JOIN u ON x.g=u.g ORDER BY u.v",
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
