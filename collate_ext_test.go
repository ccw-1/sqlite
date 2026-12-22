package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDecimalUintCollations(t *testing.T) {
	if !oracleAtLeast(t, 3, 54) {
		t.Skip("oracle is older than 3.54")
	}

	path := filepath.Join(t.TempDir(), "coll.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT '1.2' = '1.20' COLLATE decimal, '1.2' < '1.3' COLLATE decimal, 'abc' = '0' COLLATE decimal",
		"SELECT '10' < '9' COLLATE uint, 'a2' < 'a10' COLLATE uint, '0010' = '10' COLLATE uint",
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
	if _, err := db.Exec("CREATE TABLE t(a TEXT COLLATE decimal, u TEXT COLLATE uint); INSERT INTO t VALUES ('1.20','a10'),('1.2','a2'),('2','a1'); CREATE INDEX ti ON t(a); CREATE UNIQUE INDEX ui ON t(u)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE c(x TEXT); INSERT INTO c VALUES ('1.20'),('1.2'),('2')"); err != nil {
		t.Fatal(err)
	}
	queries = []string{
		"SELECT x FROM c ORDER BY x COLLATE decimal",
		"SELECT x, count(*) FROM c GROUP BY x COLLATE decimal ORDER BY x+0",
		"SELECT a FROM t ORDER BY a",
		"SELECT u FROM t ORDER BY u",
		"SELECT count(*) FROM t WHERE a='1.2'",
		"SELECT a FROM t WHERE a>'1.2' ORDER BY a",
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
