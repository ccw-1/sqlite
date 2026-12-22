package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestMinMaxFromIndex(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "mm.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)")
	mustExecT(t, db, "CREATE INDEX ic ON t(c)")
	for i := 1; i <= 30; i++ {
		mustExecT(t, db, fmt.Sprintf("INSERT INTO t VALUES(%d,'%s',%d)", i, string(rune('a'+(i%5))), (i*7)%30))
	}
	for _, tc := range []struct{ sql, want string }{
		{"SELECT min(c) FROM t", "0"},
		{"SELECT max(c) FROM t", "29"},
		{"SELECT max(c)+1 FROM t", "30"},
		{"SELECT max(a) FROM t", "30"},
		{"SELECT min(a) FROM t", "1"},
		{"SELECT max(b) FROM t", "e"},
		{"SELECT min(c) FROM t WHERE c>5", "6"},
		{"SELECT max(c), min(c) FROM t", "29|0"},
		{"SELECT count(*), max(c) FROM t", "30|29"},
	} {
		if got := queryText(t, db, tc.sql); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.sql, got, tc.want)
		}
	}
	// The single aggregate shapes name the covering index seek; the others do
	// not claim it.
	for _, sql := range []string{"SELECT min(c) FROM t", "SELECT max(c) FROM t"} {
		if plan := queryText(t, db, "EXPLAIN QUERY PLAN "+sql); !strings.Contains(plan, "USING COVERING INDEX ic") {
			t.Errorf("%s: plan %q", sql, plan)
		}
	}
	// A bounded aggregate uses the covering index range, which is reported.
	if plan := queryText(t, db, "EXPLAIN QUERY PLAN SELECT min(c) FROM t WHERE c>5"); !strings.Contains(plan, "USING COVERING INDEX ic (c>?)") {
		t.Errorf("bounded min plan: %q", plan)
	}
	for _, sql := range []string{
		"SELECT max(c), min(c) FROM t",
		"SELECT count(*), max(c) FROM t",
		"SELECT max(b) FROM t",
	} {
		if plan := queryText(t, db, "EXPLAIN QUERY PLAN "+sql); strings.Contains(plan, "COVERING") {
			t.Errorf("%s: plan claims a covering seek: %q", sql, plan)
		}
	}
	// An empty table gives one NULL row.
	mustExecT(t, db, "CREATE TABLE e(x INT)")
	mustExecT(t, db, "CREATE INDEX ex ON e(x)")
	if got := queryText(t, db, "SELECT quote(max(x)) FROM e"); got != "NULL" {
		t.Fatalf("empty table: %q", got)
	}
}
