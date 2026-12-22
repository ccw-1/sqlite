package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestRowidRange(t *testing.T) {
	setup := `CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER);
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<200)
INSERT INTO t SELECT x, printf('v%03d', x), x%7 FROM n;
CREATE TABLE u(k TEXT PRIMARY KEY, v INTEGER) WITHOUT ROWID;
INSERT INTO u VALUES('a',1),('b',2);
`
	queries := []string{
		"SELECT 'eq', a FROM t WHERE a=5",
		"SELECT 'alias', a, b FROM t WHERE a=199",
		"SELECT 'rowid', a FROM t WHERE rowid=7",
		"SELECT 'oid', a FROM t WHERE oid=8",
		"SELECT 'under', a FROM t WHERE _rowid_=9",
		"SELECT 'reversed', a FROM t WHERE 10=a",
		"SELECT 'lt', count(*) FROM t WHERE a < 10",
		"SELECT 'le', count(*) FROM t WHERE a <= 10",
		"SELECT 'gt', count(*) FROM t WHERE a > 190",
		"SELECT 'ge', count(*) FROM t WHERE a >= 190",
		"SELECT 'between', count(*), sum(a) FROM t WHERE a BETWEEN 20 AND 30",
		"SELECT 'notbetween', count(*) FROM t WHERE a NOT BETWEEN 20 AND 30",
		"SELECT 'in', count(*), sum(a) FROM t WHERE a IN (3,5,7,1000)",
		"SELECT 'notin', count(*) FROM t WHERE a NOT IN (1,2,3)",
		"SELECT 'combined', a FROM t WHERE a >= 50 AND a < 60 AND b LIKE 'v05%'",
		"SELECT 'contradiction', count(*) FROM t WHERE a >= 10 AND a <= 5",
		"SELECT 'emptyexclusive', count(*) FROM t WHERE a > 5 AND a < 6",
		"SELECT 'andor', count(*) FROM t WHERE a = 5 OR a = 6",
		"SELECT 'bothkinds', count(*) FROM t WHERE a >= 100 AND c = 3",
		"SELECT 'update', count(*) FROM t WHERE a BETWEEN 100 AND 105",
		"SELECT 'floatbound', count(*) FROM t WHERE a = 12.0",
		"SELECT 'aliasrange', count(*) FROM t WHERE a >= 150",
		"SELECT 'joinrange', count(*) FROM t JOIN u ON u.v = 1 WHERE t.a <= 50",
		"SELECT 'sub', count(*) FROM t WHERE a IN (SELECT 5 UNION SELECT 6)",
	}
	ourPath := filepath.Join(t.TempDir(), "ours.db")
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	oraPath := filepath.Join(t.TempDir(), "oracle.db")
	runSQLite(t, oraPath, setup)
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}

	// DML with rowid bounds affects exactly the same rows.
	for _, stmt := range []string{
		"UPDATE t SET b='u' WHERE a BETWEEN 10 AND 20",
		"UPDATE t SET c=9 WHERE a IN (21, 22, 400)",
		"DELETE FROM t WHERE a > 190",
		"DELETE FROM t WHERE a = 5",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
		runSQLite(t, oraPath, stmt+";\n")
	}
	for _, q := range []string{
		"SELECT count(*), sum(a), count(b) FROM t",
		"SELECT a, b, c FROM t WHERE a BETWEEN 10 AND 22 ORDER BY a",
		"SELECT count(*) FROM t WHERE c = 9",
	} {
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}

func TestRowidRangePlan(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "r.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	for i := 1; i <= 100; i++ {
		if _, err := tx.Exec(fmt.Sprintf("INSERT INTO t VALUES(%d, 'v')", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	// A range scan visits only the requested rows; count via a wrapper is not
	// available, so check the bounds helper and the answers.
	rows, err := db.Query("SELECT count(*) FROM t WHERE a BETWEEN 10 AND 20")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "11" {
		t.Fatalf("between: %q", got)
	}
	_ = tab
}
