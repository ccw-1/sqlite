package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// Messages and refusals that used to differ from the C library.
func TestGapMessages(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "g.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, st := range []string{
		"CREATE TABLE t(a,b)",
		"INSERT INTO t VALUES(1,2)",
		"CREATE TABLE p2(a,b)",
		"CREATE INDEX p2i ON p2(a) WHERE b > 0",
		"INSERT INTO p2 VALUES(1,1)",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	for _, c := range []struct{ q, want string }{
		// A literal row value of two widths is misused, as the C library says.
		{"SELECT (1,2) = (1)", "row value misused"},
		{"SELECT (1,2) > (1)", "row value misused"},
		{"SELECT (1,2) = (1,2,3)", "row value misused"},
		// A subquery of the wrong width names both counts.
		{"SELECT (a,b) IN (SELECT a FROM t) FROM t", "sub-select returns 1 columns - expected 2"},
		// A hint that names a partial index the query does not imply.
		{"SELECT a FROM p2 INDEXED BY p2i ORDER BY a", "no query solution"},
	} {
		if _, err := db.Query(c.q); err == nil {
			t.Errorf("%s: no error", c.q)
		} else if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.q, err, c.want)
		}
	}
	// The hint is honoured when the predicate is there.
	if got := queryText(t, db, "SELECT a FROM p2 INDEXED BY p2i WHERE b > 0"); got != "1" && got != "1\n" {
		t.Fatalf("implied hint: %q", got)
	}
	// A derived table without an alias is accepted, in an UPDATE and a SELECT.
	if _, err := db.Exec("UPDATE t SET a = 9 FROM (SELECT 1 AS x)"); err != nil {
		t.Fatalf("unaliased UPDATE FROM: %v", err)
	}
	if got := queryText(t, db, "SELECT a FROM t"); got != "9" && got != "9\n" {
		t.Fatalf("unaliased UPDATE FROM rows: %q", got)
	}
	if got := queryText(t, db, "SELECT * FROM (SELECT 1)"); got != "1" && got != "1\n" {
		t.Fatalf("unaliased derived table: %q", got)
	}
}
