package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func subqueryFixture(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);
CREATE TABLE u(a INTEGER PRIMARY KEY, c INTEGER);
INSERT INTO t VALUES (1,'one'),(2,'two'),(3,'three'),(4,'four');
INSERT INTO u VALUES (2,20),(3,30),(4,40);
`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestSubqueries(t *testing.T) {
	db := subqueryFixture(t)
	defer db.Close()
	queries := []string{
		"SELECT a,(SELECT max(c) FROM u) FROM t ORDER BY a",
		"SELECT a FROM t WHERE a IN (SELECT a FROM u WHERE c > 20) ORDER BY a",
		"SELECT a FROM t WHERE a IN (SELECT a FROM u) ORDER BY a",
		"SELECT a FROM t WHERE a = (SELECT max(a) FROM u) ORDER BY a",
		"SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM u WHERE c > 20)",
		"SELECT count(*) FROM t WHERE NOT EXISTS (SELECT 1 FROM u WHERE c > 100)",
		"SELECT count(*) FROM t WHERE a IN (SELECT a FROM u WHERE c > 100)",
		"SELECT count(*) FROM t WHERE a NOT IN (SELECT a FROM u WHERE c > 100)",
		"SELECT count(*) FROM t WHERE a IN (SELECT a FROM u WHERE 0)",
		"SELECT a FROM t WHERE a IN (1,3) ORDER BY a",
		"SELECT a FROM t WHERE a NOT IN (1,3) ORDER BY a",
		"SELECT a FROM t WHERE b IN (SELECT b FROM t WHERE a <= 2) ORDER BY a",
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

func TestSubqueriesInDML(t *testing.T) {
	db := subqueryFixture(t)
	defer db.Close()
	res, err := db.Exec("UPDATE t SET b='hit' WHERE a IN (SELECT a FROM u WHERE c >= 30)")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 2 {
		t.Fatalf("updated %d", res.RowsAffected)
	}
	res, err = db.Exec("DELETE FROM t WHERE a IN (SELECT a FROM u WHERE c = 20)")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 1 {
		t.Fatalf("deleted %d", res.RowsAffected)
	}
	rows, err := db.Query("SELECT a,b FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	want := runSQLite(t, db.Path(), "SELECT a,b FROM t ORDER BY a;\n")
	if strings.TrimSpace(got) != strings.TrimSpace(want) {
		t.Fatalf("after DML:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
