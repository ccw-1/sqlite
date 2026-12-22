package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestCoveringScanForGroups(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "cov.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)")
	mustExecT(t, db, "CREATE INDEX ic ON t(c)")
	mustExecT(t, db, "CREATE INDEX icb ON t(c,b)")
	// 40 rows: c cycles 1..4 and b cycles through letters.
	for i := 1; i <= 40; i++ {
		mustExecT(t, db, fmt.Sprintf("INSERT INTO t VALUES(%d,'%s',%d)", i, string(rune('a'+(i%5))), i%4))
	}
	// A group over an indexed column is answered from the index alone.
	for _, sql := range []string{
		"SELECT c, count(*) FROM t GROUP BY c",
		"SELECT DISTINCT c FROM t",
		"SELECT DISTINCT c FROM t ORDER BY c DESC",
	} {
		plan := queryText(t, db, "EXPLAIN QUERY PLAN "+sql)
		if !strings.Contains(plan, "USING COVERING INDEX ic") {
			t.Errorf("%s: plan %q", sql, plan)
		}
		if strings.Contains(plan, "TEMP B-TREE FOR GROUP BY") || strings.Contains(plan, "TEMP B-TREE FOR DISTINCT") {
			t.Errorf("%s: plan still groups through a b-tree: %q", sql, plan)
		}
	}
	if got := queryText(t, db, "SELECT DISTINCT c FROM t ORDER BY c"); got != "0\n1\n2\n3" {
		t.Fatalf("distinct c: %q", got)
	}
	if got := queryText(t, db, "SELECT c, count(*) FROM t GROUP BY c ORDER BY c"); got != "0|10\n1|10\n2|10\n3|10" {
		t.Fatalf("count by c: %q", got)
	}
	// The rowid alias is part of an index entry, so an aggregate over it is
	// covered too, which is what the C library reports.
	sql := "SELECT c, sum(a) FROM t GROUP BY c ORDER BY c"
	plan := queryText(t, db, "EXPLAIN QUERY PLAN "+sql)
	if !strings.Contains(plan, "USING COVERING INDEX ic") {
		t.Errorf("sum(a) should be covered: %q", plan)
	}
	if got := queryText(t, db, sql); got != "0|220\n1|190\n2|200\n3|210" {
		t.Fatalf("sum by c: %q", got)
	}
	// A filter still applies through the covering scan.
	if got := queryText(t, db, "SELECT c, count(*) FROM t WHERE c>1 GROUP BY c ORDER BY c"); got != "2|10\n3|10" {
		t.Fatalf("filtered group: %q", got)
	}
}
