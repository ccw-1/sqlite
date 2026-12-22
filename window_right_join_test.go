package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowOverRightFullJoin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wrj.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT); CREATE TABLE u(g INT, v INT); INSERT INTO t VALUES (1),(2); INSERT INTO u VALUES (2,20),(3,30)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT t.g, u.v, sum(u.v) OVER (PARTITION BY u.g) FROM t RIGHT JOIN u ON t.g=u.g ORDER BY u.g",
		"SELECT t.g, u.v, row_number() OVER (ORDER BY u.g) FROM t FULL JOIN u ON t.g=u.g ORDER BY u.g, t.g",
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
