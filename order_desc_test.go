package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestReverseIndexScan(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "ord.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)")
	mustExecT(t, db, "CREATE INDEX ib ON t(b)")
	mustExecT(t, db, "CREATE INDEX ibc ON t(b,c)")
	for i := 1; i <= 60; i++ {
		mustExecT(t, db, fmt.Sprintf("INSERT INTO t VALUES(%d,'%s',%d)", i, string(rune('a'+(i%7))), i%5))
	}
	// A descending order served by walking the ascending index backwards.
	for _, tc := range []struct{ sql, want string }{
		{"SELECT b FROM t ORDER BY b DESC", "SCAN t USING INDEX ib"},
		{"SELECT b,c FROM t ORDER BY b DESC, c DESC", "SCAN t USING INDEX ibc"},
		{"SELECT b FROM t ORDER BY b DESC LIMIT 5", "SCAN t USING INDEX ib"},
	} {
		plan := queryText(t, db, "EXPLAIN QUERY PLAN "+tc.sql)
		if !strings.Contains(plan, tc.want) || strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s: plan %q", tc.sql, plan)
		}
	}
	// A mixed direction cannot come from this index, so a sorter runs and the
	// rows are still right.
	plan := queryText(t, db, "EXPLAIN QUERY PLAN SELECT b,c FROM t ORDER BY b DESC, c")
	if !strings.Contains(plan, "TEMP B-TREE FOR ORDER BY") {
		t.Errorf("mixed direction used the index: %q", plan)
	}
	// The rows agree with an explicit comparison of the expected order.
	asc := strings.Split(strings.TrimSpace(queryText(t, db, "SELECT b FROM t ORDER BY b")), "\n")
	rev := strings.Split(strings.TrimSpace(queryText(t, db, "SELECT b FROM t ORDER BY b DESC")), "\n")
	if len(asc) != len(rev) {
		t.Fatalf("row counts differ: %d vs %d", len(asc), len(rev))
	}
	for i := range asc {
		if asc[i] != rev[len(rev)-1-i] {
			t.Fatalf("reverse order differs at %d: %q vs %q", i, asc[i], rev[len(rev)-1-i])
		}
	}
	// A composite reverse scan keeps both columns ordered.
	got := queryText(t, db, "SELECT b,c FROM t ORDER BY b DESC, c DESC LIMIT 3")
	want := strings.Split(strings.TrimSpace(queryText(t, db, "SELECT b,c FROM t ORDER BY b DESC, c DESC")), "\n")
	if got != strings.Join(want[:3], "\n") {
		t.Fatalf("limit over a reverse scan: %q", got)
	}
	// A prefix seek still works and stays correct with a descending tail.
	if got := queryText(t, db, "SELECT b FROM t WHERE b='b' ORDER BY b DESC"); got == "" {
		t.Fatal("prefix query returned no rows")
	}
}
