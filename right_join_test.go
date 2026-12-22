package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRightAndFullJoin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rf.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); CREATE TABLE u(a INT, c TEXT); INSERT INTO t VALUES (1,'one'),(2,'two'); INSERT INTO u VALUES (2,'two-u'),(3,'three-u')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT t.a,t.b,u.a,u.c FROM t RIGHT JOIN u ON t.a=u.a ORDER BY u.a",
		"SELECT t.a,u.a FROM t FULL OUTER JOIN u ON t.a=u.a ORDER BY coalesce(t.a,u.a)",
		"SELECT count(*) FROM t RIGHT JOIN u ON t.a=u.a",
		"SELECT t.b,u.c FROM t FULL JOIN u ON t.a=u.a WHERE u.c IS NOT NULL ORDER BY u.c",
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
}
