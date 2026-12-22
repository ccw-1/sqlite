package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// An IN list on an index column is one seek per value, so scattered values do
// not read the range between them.
func TestIndexPointSeeks(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "pt.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, c INT, d INT, s TEXT)")
	mustExecT(t, db, "CREATE INDEX ic ON t(c)")
	mustExecT(t, db, "CREATE INDEX icd ON t(c,d)")
	mustExecT(t, db, "CREATE INDEX idesc ON t(c DESC)")
	mustExecT(t, db, "CREATE INDEX is_ ON t(s)")
	for i := 0; i < 60; i++ {
		mustExecT(t, db, fmt.Sprintf("INSERT INTO t VALUES(%d,%d,%d,'%s')", i+1, i%7, i%3, string(rune('a'+i%4))))
	}
	for _, tc := range []struct{ sql, want string }{
		{"SELECT c FROM t WHERE c IN (1,2)", "SEARCH t USING COVERING INDEX ic (c=?)"},
		{"SELECT s FROM t WHERE s IN ('a','c')", "SEARCH t USING COVERING INDEX is_ (s=?)"},
		// The points follow an equality prefix on a composite index.
		{"SELECT c,d FROM t WHERE c=3 AND d IN (0,2)", "SEARCH t USING COVERING INDEX icd (c=? AND d=?)"},
	} {
		if got := queryText(t, db, "EXPLAIN QUERY PLAN "+tc.sql); !strings.Contains(got, tc.want) {
			t.Errorf("%s: plan %q lacks %q", tc.sql, got, tc.want)
		}
	}
	for _, tc := range []struct{ sql, want string }{
		{"SELECT count(*) FROM t WHERE c IN (1,2)", "18"},
		{"SELECT count(*) FROM t WHERE c IN (1,2,1,2)", "18"},
		{"SELECT count(*) FROM t WHERE c IN (1,NULL,2)", "18"},
		{"SELECT count(*) FROM t WHERE c IN ()", "0"},
		{"SELECT count(*) FROM t WHERE c IN (99)", "0"},
		{"SELECT count(*) FROM t WHERE c IN (SELECT d FROM t WHERE d=2)", "9"},
		{"SELECT count(*) FROM t WHERE c=3 AND d IN (0,2)", "6"},
	} {
		if got := queryText(t, db, tc.sql); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.sql, got, tc.want)
		}
	}
	// A descending index cannot be walked point by point in ascending order,
	// so the plan falls back and the rows are still right.
	if got := queryText(t, db, "SELECT count(*) FROM t WHERE c IN (1,6)"); got != "17" {
		t.Fatalf("descending index rows: %q", got)
	}
	// The seek returns the rows themselves, not just their keys.
	want := queryText(t, db, "SELECT sum(a) FROM t WHERE c=0 OR c=6")
	if got := queryText(t, db, "SELECT sum(a) FROM t WHERE c IN (0,6)"); got != want {
		t.Fatalf("rows from point seeks: %q", got)
	}
}
