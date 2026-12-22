package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// runDifferential runs setup and statements on both engines and compares the
// result of every statement.
func runDifferential(t *testing.T, setup string, statements []string) {
	t.Helper()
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
	for _, q := range statements {
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		upper := strings.ToUpper(strings.TrimSpace(q))
		if !strings.HasPrefix(upper, "SELECT") && !strings.HasPrefix(upper, "WITH") {
			if _, err := db.Exec(q); err != nil {
				t.Errorf("%s: %v", q, err)
			}
			if want != "" {
				t.Errorf("%s: oracle produced %q", q, want)
			}
			continue
		}
		rows, err := db.Query(q)
		var got string
		if err != nil {
			got = "ERR " + err.Error()
		} else {
			got = strings.TrimSpace(rowsText(collect(t, rows)))
		}
		if got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}

func TestAffinityStorage(t *testing.T) {
	setup := `CREATE TABLE t(i INTEGER, r REAL, tx TEXT, n NUMERIC, b BLOB, u);
INSERT INTO t VALUES('12','12.0','12','12.5',12,'12');
`
	runDifferential(t, setup, []string{
		"SELECT typeof(i), i, typeof(r), r, typeof(tx), tx, typeof(n), n, typeof(b), typeof(u) FROM t",
		"SELECT i+1, r+1, tx||'!' FROM t",
	})
	// Numeric strings with trailing text are not converted.
	setup2 := `CREATE TABLE t(i INTEGER, r REAL, n NUMERIC);
INSERT INTO t VALUES('12abc','12abc','12abc');
`
	runDifferential(t, setup2, []string{
		"SELECT typeof(i), i, typeof(r), r, typeof(n), n FROM t",
	})
	// UPDATE, INSERT SELECT and STRICT tables.
	setup3 := `CREATE TABLE t(i INTEGER, tx TEXT);
INSERT INTO t VALUES(1, 'a');
CREATE TABLE s(i INT, tx TEXT) STRICT;
INSERT INTO s SELECT 7, 'seven';
CREATE TABLE w(k TEXT PRIMARY KEY, v INTEGER) WITHOUT ROWID;
INSERT INTO w VALUES('k', '99');
`
	runDifferential(t, setup3, []string{
		"UPDATE t SET i='42', tx=7",
		"SELECT typeof(i), i, typeof(tx), tx FROM t",
		"SELECT typeof(i), i, typeof(tx), tx FROM s",
		"SELECT typeof(v), v FROM w",
		"UPDATE s SET i='8'",
		"SELECT typeof(i), i FROM s",
	})
}

func TestAffinityCompare(t *testing.T) {
	setup := `CREATE TABLE t(i INTEGER, r REAL, tx TEXT, n NUMERIC, b BLOB);
INSERT INTO t VALUES(12, 12.0, '12', 12, 12), (13, 13.5, '13', '13.5', x'3133');
CREATE INDEX ti ON t(i);
CREATE INDEX tr ON t(r);
CREATE INDEX ttx ON t(tx);
CREATE TABLE ri(a INTEGER PRIMARY KEY, s TEXT);
INSERT INTO ri VALUES(1, 'x'), (2, 'y');
`
	runDifferential(t, setup, []string{
		"SELECT 'i-tx', count(*) FROM t WHERE i='12'",
		"SELECT 'i-textcol', count(*) FROM t WHERE i=tx",
		"SELECT 'tx-i', count(*) FROM t WHERE tx=12",
		"SELECT 'tx-icol', count(*) FROM t WHERE tx=i",
		"SELECT 'r-tx', count(*) FROM t WHERE r='12'",
		"SELECT 'r-text', count(*) FROM t WHERE r='13.5'",
		"SELECT 'n-tx', count(*) FROM t WHERE n='13.5'",
		"SELECT 'n-text', count(*) FROM t WHERE n=13.5",
		"SELECT 'b-tx', count(*) FROM t WHERE b='12'",
		"SELECT 'i-b', count(*) FROM t WHERE i=b",
		"SELECT 'i-in', count(*) FROM t WHERE i IN ('12','13')",
		"SELECT 'i-between', count(*) FROM t WHERE i BETWEEN '12' AND '12'",
		"SELECT 'i-is', count(*) FROM t WHERE i IS '12'",
		"SELECT 'i-lt', count(*) FROM t WHERE i < '13'",
		"SELECT 'i-ne', count(*) FROM t WHERE i <> '12'",
		"SELECT 'i-12.5', count(*) FROM t WHERE i=12.5",
		"SELECT 'i-120', count(*) FROM t WHERE i='12.0'",
		"SELECT 'i-spaces', count(*) FROM t WHERE i=' 12 '",
		"SELECT 'i-plus', count(*) FROM t WHERE i='+12'",
		"SELECT 'i-exp', count(*) FROM t WHERE i='12e0'",
		"SELECT 'i-hex', count(*) FROM t WHERE i='0x10'",
		"SELECT 'i-junk', count(*) FROM t WHERE i='12abc'",
		"SELECT 'index-eq', i FROM t INDEXED BY ti WHERE i='13'",
		"SELECT 'index-range', count(*) FROM t INDEXED BY ti WHERE i>='12' AND i<'14'",
		"SELECT 'index-text', tx FROM t INDEXED BY ttx WHERE tx=12",
		"SELECT 'rowid-str', s FROM ri WHERE a='2'",
		"SELECT 'rowid-range', count(*) FROM ri WHERE a BETWEEN '1' AND '2'",
		"SELECT 'not-indexed', count(*) FROM t NOT INDEXED WHERE i='13'",
		"SELECT 'join-aff', count(*) FROM ri JOIN t ON t.i = ri.a",
		"SELECT 'insert-sel', count(*) FROM t WHERE i IN (SELECT '13')",
	})
}

func TestAffinityDML(t *testing.T) {
	setup := `CREATE TABLE t(i INTEGER, tx TEXT);
INSERT INTO t VALUES(12, '12'), (13, '13');
CREATE TABLE u(a INTEGER PRIMARY KEY, v TEXT);
INSERT INTO u VALUES(1, 'x'), (2, 'y');
`
	statements := []string{
		"UPDATE t SET tx='u' WHERE i='12'",
		"SELECT i, tx FROM t ORDER BY i",
		"DELETE FROM t WHERE i='13'",
		"SELECT count(*) FROM t",
		"UPDATE u SET v='z' WHERE a='1'",
		"SELECT a, v FROM u ORDER BY a",
		"DELETE FROM u WHERE a='2'",
		"SELECT count(*) FROM u",
	}
	runDifferential(t, setup, statements)
}

func TestAffinityGrouped(t *testing.T) {
	setup := `CREATE TABLE t(g TEXT, i INTEGER, tx TEXT);
INSERT INTO t VALUES('a',12,'12'),('a',13,'13'),('b',1,'1');
`
	runDifferential(t, setup, []string{
		"SELECT g, count(*) FROM t GROUP BY g HAVING sum(i) > '12' ORDER BY g",
		"SELECT g, max(i) = '13' FROM t GROUP BY g ORDER BY g",
		"SELECT g, count(*) FROM t GROUP BY g HAVING max(i) BETWEEN '12' AND '13' ORDER BY g",
		"SELECT i = '12', count(*) FROM t GROUP BY 1 ORDER BY 1",
		"SELECT sum(i) FROM t WHERE tx = 12",
	})
}
