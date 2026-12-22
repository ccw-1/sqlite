package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// completion is the shell's completion helper: eponymous only, one column, and
// candidates are this engine's SQL keywords plus schema objects that start with
// the last word of the prefix.
func TestCompletionModule(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "c.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE people(id INTEGER PRIMARY KEY, name TEXT, email TEXT)")
	mustExecT(t, db, "CREATE TABLE orders(oid INTEGER, person_id INT)")
	mustExecT(t, db, "CREATE VIEW vpeople AS SELECT name FROM people")
	for _, tc := range []struct{ sql, want string }{
		{"SELECT * FROM completion('SEL')", "SELECT"},
		{"SELECT * FROM completion('CREATE TA')", "TABLE"},
		{"SELECT * FROM completion('SELECT * FROM pe')", "people"},
		{"SELECT * FROM completion('SELECT * FROM vp')", "vpeople"},
		{"SELECT * FROM completion('SELECT people.')", "email\nid\nname"},
		{"SELECT * FROM completion('SELECT * FROM people WHERE em')", "email"},
		{"SELECT * FROM completion('SELECT * FROM orders WHERE oi')", "oid"},
	} {
		if got := queryText(t, db, tc.sql); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.sql, got, tc.want)
		}
	}
	r, err := db.Query("SELECT * FROM completion('x') LIMIT 0")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.Columns(), ","); got != "candidate" {
		t.Fatalf("columns: %q", got)
	}
	r.Close()
	// A prefix with no match returns no rows rather than an error.
	if got := queryText(t, db, "SELECT count(*) FROM completion('zzzz')"); got != "0" {
		t.Fatalf("no-match count: %q", got)
	}
	// The module is eponymous only, as in the shell.
	if _, err := db.Exec("CREATE VIRTUAL TABLE c USING completion"); err == nil {
		t.Fatal("CREATE VIRTUAL TABLE accepted the completion module")
	} else if !strings.Contains(err.Error(), "no such module") {
		t.Fatalf("unexpected error: %v", err)
	}
	// It is listed with the other modules.
	if got := queryText(t, db, "PRAGMA module_list"); !strings.Contains(got, "completion") {
		t.Fatalf("module list lacks completion: %q", got)
	}
}
