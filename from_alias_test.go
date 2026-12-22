package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestImplicitFromAliases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alias.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1),(2)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT x.a FROM t x ORDER BY x.a",
		"SELECT x.a FROM (SELECT a FROM t) x ORDER BY x.a",
		"SELECT x.a, y.a FROM t x JOIN t y ON x.a=y.a ORDER BY x.a",
		"SELECT x.a FROM t AS x WHERE x.a > 1",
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
