package sqlite

import (
	"path/filepath"
	"testing"
)

// Review finding F5: a leading comment made the dispatcher reject a legal
// statement, and a multi-statement script with a comment between statements applied
// only the first part.
func TestLeadingComments(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "cm.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	queries := []struct {
		sql  string
		want string
	}{
		{"-- hi\nSELECT 1", "1"},
		{"/* hi */ SELECT 1", "1"},
		{"  -- a\n/* b */  SELECT 2", "2"},
		{"/* multi\n   line */\nSELECT 3", "3"},
	}
	for _, c := range queries {
		if got := trimRows(queryText(t, db, c.sql)); got != c.want {
			t.Errorf("%q = %q, want %q", c.sql, got, c.want)
		}
	}
	// A comment before a statement, and between the statements of a script.
	for _, s := range []string{
		"-- hi\nINSERT INTO t VALUES(1,'x')",
		"/* c */ CREATE TABLE u(a INTEGER)",
		"CREATE TABLE v(a);\n-- c\nINSERT INTO v VALUES(1);",
		"/* c */ CREATE INDEX vi ON v(a); -- tail\nINSERT INTO v VALUES(2);",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Errorf("Exec(%q): %v", s, err)
		}
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM v")); got != "2" {
		t.Errorf("v holds %q rows, want 2", got)
	}
	if got := trimRows(queryText(t, db, "-- count\nSELECT count(*) FROM t")); got != "1" {
		t.Errorf("t holds %q rows, want 1", got)
	}
}
