package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestIndexInRangeAndEquality covers an IN list on the leading column of a
// composite index together with a range or equality on a later column. The
// planner must seek each IN value and apply the later bound to that column,
// not use the later bound as the leading seek key.
func TestIndexInRangeAndEquality(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inrange.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oracle := filepath.Join(t.TempDir(), "inrange-oracle.db")
	for _, q := range []string{
		"CREATE TABLE t(a TEXT, b INT, c TEXT, d INT)",
		"CREATE INDEX tbc ON t(b, c)",
		"INSERT INTO t VALUES('a',1,'a',1),('b',1,'z',2),('c',2,'a',3),('d',2,'z',4),('e',3,'z',5)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		runSQLite(t, oracle, q+";\n")
	}
	for _, q := range []string{
		"SELECT a FROM t WHERE b IN (1,2) AND c > 'm' ORDER BY a",
		"SELECT a FROM t WHERE b IN (1,2) AND c >= 'a' AND c < 'z' ORDER BY a",
		"SELECT a FROM t WHERE b IN (1,2) AND c = 'z' ORDER BY a",
		"SELECT a FROM t WHERE b IN (1,2) AND c > 'm'",
		"SELECT a FROM t WHERE c > 'm'",
		"SELECT a FROM t WHERE b > 0 AND c > 'm'",
	} {
		got := strings.TrimSpace(rowsTextSQLite(collect(t, mustQuery(t, db, q))))
		want := strings.TrimSpace(runSQLite(t, oracle, q+";"))
		if got != want {
			t.Errorf("%s\nours: %q\nC:    %q", q, got, want)
		}
	}
}
