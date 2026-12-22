package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestOrderAndGroupAliases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oa.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); INSERT INTO t VALUES (2,'b'),(1,'a'),(3,'c')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a+1 AS x FROM t ORDER BY x",
		"SELECT a AS x FROM t ORDER BY x DESC",
		"SELECT b AS x, count(*) AS n FROM t GROUP BY x ORDER BY x",
		"SELECT a AS x FROM t ORDER BY x LIMIT 2",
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
