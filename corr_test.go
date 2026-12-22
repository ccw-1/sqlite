package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func corrFixture(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "corr.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);
CREATE TABLE u(a INTEGER PRIMARY KEY, c INTEGER);
INSERT INTO t VALUES (1,'one'),(2,'two'),(3,'three'),(4,'four');
INSERT INTO u VALUES (1,10),(2,20),(3,30);
`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestCorrelatedSubqueries(t *testing.T) {
	db := corrFixture(t)
	defer db.Close()
	queries := []string{
		"SELECT a,(SELECT c FROM u WHERE u.a=t.a) FROM t ORDER BY a",
		"SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.a=t.a) ORDER BY a",
		"SELECT a FROM t WHERE NOT EXISTS (SELECT 1 FROM u WHERE u.a=t.a) ORDER BY a",
		"SELECT a FROM t WHERE (SELECT c FROM u WHERE u.a=t.a) > 15 ORDER BY a",
		"SELECT t.a,x.c FROM t JOIN u AS x ON x.a=t.a WHERE EXISTS (SELECT 1 FROM u WHERE u.a=t.a AND u.c>15) ORDER BY t.a",
		"SELECT a FROM t WHERE a IN (SELECT u.a FROM u WHERE u.c >= t.a*10) ORDER BY a",
		"SELECT a FROM t WHERE a NOT IN (SELECT u.a FROM u WHERE u.c >= t.a*10) ORDER BY a",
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

func TestCorrelatedDML(t *testing.T) {
	db := corrFixture(t)
	defer db.Close()
	if _, err := db.Exec("UPDATE t SET b='hit' WHERE EXISTS (SELECT 1 FROM u WHERE u.a=t.a AND u.c>=20)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a,b FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	want := runSQLite(t, db.Path(), "SELECT a,b FROM t ORDER BY a;\n")
	if strings.TrimSpace(got) != strings.TrimSpace(want) {
		t.Fatalf("correlated update:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if _, err := db.Exec("DELETE FROM t WHERE a IN (SELECT u.a FROM u WHERE u.c >= t.a*10)"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT a,b FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	got = rowsText(collect(t, rows))
	want = runSQLite(t, db.Path(), "SELECT a,b FROM t ORDER BY a;\n")
	if strings.TrimSpace(got) != strings.TrimSpace(want) {
		t.Fatalf("correlated delete:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestCorrelatedDMLInTransaction(t *testing.T) {
	db := corrFixture(t)
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE t SET b='hit' WHERE EXISTS (SELECT 1 FROM u WHERE u.a=t.a AND u.c>=20)"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("DELETE FROM t WHERE a IN (SELECT u.a FROM u WHERE u.c >= t.a*10)"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a,b FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	want := runSQLite(t, db.Path(), "SELECT a,b FROM t ORDER BY a;\n")
	if strings.TrimSpace(got) != strings.TrimSpace(want) {
		t.Fatalf("correlated DML in transaction:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestCorrelatedGrouping(t *testing.T) {
	path := filepath.Join(t.TempDir(), "corrgroup.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE tg(a INTEGER, b TEXT);
CREATE TABLE u(a INTEGER PRIMARY KEY, c INTEGER);
INSERT INTO tg VALUES (1,'x'),(1,'y'),(2,'x'),(2,'y'),(2,'z'),(3,'x');
INSERT INTO u VALUES (1,10),(2,20),(3,30);
`); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a,count(*),(SELECT max(c) FROM u WHERE u.a=tg.a) FROM tg GROUP BY a ORDER BY a",
		"SELECT a,count(*) FROM tg GROUP BY a HAVING (SELECT count(*) FROM u WHERE u.a=tg.a)>0 ORDER BY a",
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
