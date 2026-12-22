package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowOverLeftJoin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wlj.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT); CREATE TABLE u(g INT, v INT); INSERT INTO t VALUES (1),(2),(3); INSERT INTO u VALUES (1,10),(1,20),(2,30)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT t.g, u.v, sum(u.v) OVER (PARTITION BY t.g) FROM t LEFT JOIN u ON t.g=u.g ORDER BY t.g,u.v",
		"SELECT t.g, row_number() OVER (ORDER BY t.g, u.v) FROM t LEFT JOIN u ON t.g=u.g ORDER BY t.g,u.v",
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
