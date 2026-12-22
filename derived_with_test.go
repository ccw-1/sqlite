package sqlite

import (
	"path/filepath"
	"testing"
)

// TestWithInDerivedTable accepts a WITH clause inside a derived table, which the
// C library does too. The derived table runs as its own statement, so its CTEs are
// its own; an outer CTE is still visible because the statement text is expanded
// before it runs.
func TestWithInDerivedTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dw.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a, b)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'x'),(2,'y')")
	cases := []struct{ sql, want string }{
		{"SELECT * FROM (WITH c AS (SELECT a FROM t) SELECT * FROM c ORDER BY a)", "1\n2"},
		{"SELECT * FROM (WITH c AS (SELECT a, b FROM t) SELECT a FROM c) ORDER BY 1", "1\n2"},
		{"SELECT n FROM (WITH c(v) AS (VALUES(1),(2)) SELECT v AS n FROM c) ORDER BY n", "1\n2"},
		{"SELECT * FROM (WITH c AS (SELECT a FROM t) SELECT a FROM c) ORDER BY a", "1\n2"},
		{"SELECT o FROM (WITH c AS (SELECT a FROM t) SELECT a AS o FROM c) ORDER BY o", "1\n2"},
		// An outer CTE is in scope inside the derived table's own WITH clause.
		{"WITH c AS (SELECT a FROM t) SELECT * FROM (WITH d AS (SELECT a+1 AS a FROM c) SELECT * FROM d) ORDER BY a", "2\n3"},
		// A JOIN whose left side is a derived WITH statement.
		{"SELECT c.a, t.b FROM (WITH c AS (SELECT a FROM t) SELECT * FROM c) c JOIN t ON t.a = c.a ORDER BY 1", "1|x\n2|y"},
	}
	for _, c := range cases {
		got := queryText(t, db, c.sql)
		if got != c.want {
			t.Errorf("%s\n got %q, want %q", c.sql, got, c.want)
		}
	}
	// The derived table is a real statement: its syntax is checked.
	if _, err := db.Query("SELECT * FROM (WITH c AS (SELECT) SELECT * FROM c)"); err == nil {
		t.Errorf("a broken CTE body inside a derived table was accepted")
	}
	if _, err := db.Query("SELECT * FROM (WITH)"); err == nil {
		t.Errorf("a bare WITH inside a derived table was accepted")
	}
}

// TestOrderByOrdinalWithStar pins the fix for a crash: an ORDER BY ordinal that
// names a star item used to resolve to that item's nil expression, and every
// execution path dereferenced it.
func TestOrderByOrdinalWithStar(t *testing.T) {
	path := filepath.Join(t.TempDir(), "os.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE a(x)")
	mustExecT(t, db, "CREATE TABLE b(y)")
	mustExecT(t, db, "INSERT INTO a VALUES(2),(1)")
	mustExecT(t, db, "INSERT INTO b VALUES(10)")
	cases := []struct{ sql, want string }{
		{"SELECT * FROM a ORDER BY 1", "1\n2"},
		{"SELECT * FROM a, b ORDER BY 1", "1|10\n2|10"},
		{"SELECT * FROM a, b ORDER BY 2, 1", "1|10\n2|10"},
		{"SELECT * FROM (SELECT x, y FROM a, b) ORDER BY 1", "1|10\n2|10"},
		{"SELECT * FROM a JOIN b ON 1=1 ORDER BY 2 DESC, 1", "1|10\n2|10"},
		{"SELECT * FROM a GROUP BY x ORDER BY 1", "1\n2"},
		{"SELECT * FROM a ORDER BY 1 DESC", "2\n1"},
	}
	for _, c := range cases {
		got := queryText(t, db, c.sql)
		if got != c.want {
			t.Errorf("%s\n got %q, want %q", c.sql, got, c.want)
		}
	}
	for _, bad := range []string{
		"SELECT * FROM a ORDER BY 2",
		"SELECT * FROM a, b ORDER BY 3",
		"SELECT * FROM a GROUP BY 2",
	} {
		if _, err := db.Query(bad); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}
