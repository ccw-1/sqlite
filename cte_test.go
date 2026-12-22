package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCommonTableExpressions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cte.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); INSERT INTO t VALUES (1,'one'),(2,'two'),(3,'three')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"WITH c AS (SELECT a FROM t WHERE a > 1) SELECT a FROM c ORDER BY a",
		"WITH c AS (SELECT a,b FROM t), d AS (SELECT a FROM c WHERE a >= 2) SELECT a FROM d ORDER BY a",
		"WITH c AS (SELECT a FROM t) SELECT c.a FROM c ORDER BY c.a",
		"WITH c AS (SELECT 1 AS a UNION ALL SELECT 2) SELECT a FROM c ORDER BY a",
		"WITH c AS (SELECT a FROM t WHERE a > 1) SELECT count(*) FROM c",
		"WITH c AS (SELECT a FROM t) SELECT t.a FROM t JOIN c ON c.a=t.a ORDER BY t.a",
		"WITH c AS (SELECT a FROM t) SELECT x.a FROM c AS x ORDER BY x.a",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := rowsText(collect(t, rows))
		want := runSQLite(t, path, q+";")
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	recursive := []string{
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 5) SELECT x FROM c ORDER BY x",
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 3) SELECT sum(x) FROM c",
	}
	for _, q := range recursive {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := rowsText(collect(t, rows))
		want := runSQLite(t, path, q+";")
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	withCols := "WITH c(x) AS (SELECT a FROM t WHERE a > 1) SELECT x FROM c ORDER BY x"
	rows, err := db.Query(withCols)
	if err != nil {
		t.Fatalf("%s: %v", withCols, err)
	}
	got := rowsText(collect(t, rows))
	want := runSQLite(t, path, withCols+";")
	if strings.TrimSpace(got) != strings.TrimSpace(want) {
		t.Fatalf("CTE columns:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
