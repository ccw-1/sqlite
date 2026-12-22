package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func qpDB(t *testing.T) *DB {
	t.Helper()
	db, err := Create(filepath.Join(t.TempDir(), "qp.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, ddl := range []string{
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)",
		"CREATE INDEX ti ON t(b)",
		"CREATE INDEX tc ON t(c)",
		"CREATE TABLE u(k INTEGER PRIMARY KEY, d TEXT)",
		"INSERT INTO t VALUES(1,'x',1),(2,'y',2)",
		"INSERT INTO u VALUES(1,'a'),(2,'b'),(3,'c')",
	} {
		mustExecT(t, db, ddl)
	}
	return db
}

// The plan description must name the seek the executor uses: the rowid for a
// bounded rowid and for a join on the rowid.
func TestQueryPlanNamesRowidSeeks(t *testing.T) {
	db := qpDB(t)
	for _, tc := range []struct{ sql, want string }{
		{"SELECT * FROM t WHERE a=1", "SEARCH t USING INTEGER PRIMARY KEY (rowid=?)"},
		// The comparison the bound came from is named, as the C library names it.
		{"SELECT * FROM t WHERE a>5", "SEARCH t USING INTEGER PRIMARY KEY (rowid>?)"},
		{"SELECT * FROM t WHERE a>=5 AND a<=9", "SEARCH t USING INTEGER PRIMARY KEY (rowid>? AND rowid<?)"},
		{"SELECT * FROM t JOIN u ON u.k=t.a", "SEARCH u USING INTEGER PRIMARY KEY (rowid=?)"},
		{"SELECT * FROM t, u WHERE u.k=t.a", "SEARCH u USING INTEGER PRIMARY KEY (rowid=?)"},
	} {
		got := queryText(t, db, "EXPLAIN QUERY PLAN "+tc.sql)
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: plan %q lacks %q", tc.sql, got, tc.want)
		}
		if strings.Contains(got, "AUTOMATIC INDEX") {
			t.Errorf("%s: plan uses an automatic index where the rowid is available: %q", tc.sql, got)
		}
	}
}

// An index scan that supplies the ORDER BY must not report a sorter.
func TestQueryPlanOrderFromIndex(t *testing.T) {
	db := qpDB(t)
	got := queryText(t, db, "EXPLAIN QUERY PLAN SELECT * FROM t WHERE b='x' ORDER BY b")
	if strings.Contains(got, "TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("plan reports a sorter for an ordered index scan: %q", got)
	}
	if !strings.Contains(got, "USING INDEX ti") {
		t.Fatalf("plan does not use the index: %q", got)
	}
}

// A comma join whose equality sits in WHERE is a join constraint, so the inner
// table is probed instead of scanned, and the rows are unchanged.
func TestJoinProbeFromWhere(t *testing.T) {
	db := qpDB(t)
	if got := queryText(t, db, "SELECT a,d FROM t, u WHERE u.k=t.a ORDER BY a"); got != "1|a\n2|b" {
		t.Fatalf("comma join rows: %q", got)
	}
	if got := queryText(t, db, "SELECT a,d FROM t LEFT JOIN u ON u.k=t.a ORDER BY a"); got != "1|a\n2|b" {
		t.Fatalf("left join rows: %q", got)
	}
	// An index on the inner column is probed too, and a WHERE filter on the
	// outer table still applies.
	if got := queryText(t, db, "SELECT a,b FROM t, u WHERE u.k=t.a AND t.c=2"); got != "2|y" {
		t.Fatalf("filtered comma join: %q", got)
	}
	// u.k in (1,2,3), t.c in (1,2): (1,1) (2,1) (2,2) match.
	if got := queryText(t, db, "SELECT count(*) FROM t, u WHERE t.c >= u.k"); got != "3" {
		t.Fatalf("comma join with a non equality condition: %q", got)
	}
}

// An index range is reported with its comparison shape, and a BETWEEN becomes
// two bounds on the same column, including for a grouped query.
func TestQueryPlanIndexRanges(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "qr.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, c INT)")
	mustExecT(t, db, "CREATE INDEX ic ON t(c)")
	for i := 0; i < 20; i++ {
		mustExecT(t, db, fmt.Sprintf("INSERT INTO t VALUES(%d,%d)", i+1, i%5))
	}
	for _, tc := range []struct{ sql, want string }{
		{"SELECT c FROM t WHERE c=2", "SEARCH t USING COVERING INDEX ic (c=?)"},
		{"SELECT c FROM t WHERE c>1", "SEARCH t USING COVERING INDEX ic (c>?)"},
		{"SELECT c FROM t WHERE c<3", "SEARCH t USING COVERING INDEX ic (c<?)"},
		{"SELECT c FROM t WHERE c>1 AND c<4", "SEARCH t USING COVERING INDEX ic (c>? AND c<?)"},
		{"SELECT c FROM t WHERE c BETWEEN 1 AND 3", "SEARCH t USING COVERING INDEX ic (c>? AND c<?)"},
		{"SELECT c, count(*) FROM t WHERE c>0 GROUP BY c", "SEARCH t USING COVERING INDEX ic (c>?)"},
		{"SELECT c, count(*) FROM t WHERE c BETWEEN 1 AND 3 GROUP BY c", "SEARCH t USING COVERING INDEX ic (c>? AND c<?)"},
	} {
		got := queryText(t, db, "EXPLAIN QUERY PLAN "+tc.sql)
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: plan %q lacks %q", tc.sql, got, tc.want)
		}
	}
	// The BETWEEN range returns the same rows as the explicit form.
	a := queryText(t, db, "SELECT count(*) FROM t WHERE c BETWEEN 1 AND 3")
	b := queryText(t, db, "SELECT count(*) FROM t WHERE c>=1 AND c<=3")
	if a != b {
		t.Fatalf("range rows differ: %q vs %q", a, b)
	}
	if a != "12" {
		t.Fatalf("range count: %q", a)
	}
}
