package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func derivedFixture(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "derived.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);
CREATE TABLE u(a INTEGER PRIMARY KEY, c INTEGER);
INSERT INTO t VALUES (1,'one'),(2,'two'),(3,'three');
INSERT INTO u VALUES (2,20),(3,30),(4,40);
`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestDerivedTables(t *testing.T) {
	db := derivedFixture(t)
	defer db.Close()
	queries := []string{
		"SELECT x.a,x.c FROM (SELECT a,c FROM u WHERE c>20) AS x ORDER BY x.a",
		"SELECT count(*) FROM (SELECT * FROM t) AS x",
		"SELECT x.a,t.b FROM (SELECT a FROM u) AS x JOIN t ON t.a=x.a ORDER BY x.a",
		"SELECT x.a,count(*) FROM (SELECT a FROM u) AS x JOIN t ON t.a=x.a GROUP BY x.a ORDER BY x.a",
		"SELECT * FROM (SELECT a FROM u WHERE c>20) AS x ORDER BY a",
		"SELECT x.a FROM (SELECT a FROM u WHERE a IN (SELECT a FROM t WHERE a>1)) AS x ORDER BY x.a",
	}
	for _, sql := range queries {
		rows, err := db.Query(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		got := rowsText(collect(t, rows))
		want := runSQLite(t, db.Path(), sql+"\n")
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", sql, got, want)
		}
	}
}
