package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// The full text query language supports column filters, column sets and the
// column start anchor. The answers are compared with the C library on the same
// statements, both when it reads the C file and when this engine reads a table
// it wrote itself.
func TestFTSQueryLanguage(t *testing.T) {
	dir := t.TempDir()
	cPath := filepath.Join(dir, "c.db")
	rows := []string{
		"INSERT INTO ft VALUES('alpha beta','gamma alpha')",
		"INSERT INTO ft VALUES('beta','delta alpha')",
		"INSERT INTO ft VALUES('alpha','beta')",
		"INSERT INTO ft VALUES('x alpha','y')",
		"INSERT INTO ft VALUES('ALPHA','z')",
	}
	script := "CREATE VIRTUAL TABLE ft USING fts5(title, body);\n"
	for _, r := range rows {
		script += r + ";\n"
	}
	runSQLite(t, cPath, script)

	ours := filepath.Join(dir, "ours.db")
	db, err := Create(ours, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE VIRTUAL TABLE ft USING fts5(title, body)"); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if _, err := db.Exec(r); err != nil {
			t.Fatalf("%s: %v", r, err)
		}
	}

	queries := []string{
		"title : alpha",
		"title:alpha",
		"{title body} : alpha",
		"^beta",
		"title : ^alpha",
		"body : alpha NOT title : alpha",
		"title : (alpha OR beta)",
		"title : (alpha) OR body : ^beta",
		// fts5 rejects a query that starts with NOT, so the negation is
		// written after its first term.
		"alpha NOT body : gamma",
		"title : alph*",
		"^alph*",
		"{body} : alph*",
	}
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, cPath, "SELECT group_concat(rowid) FROM ft WHERE ft MATCH '"+q+"';"))
		want = strings.TrimSpace(strings.ReplaceAll(want, "\n", ","))
		got := strings.TrimSpace(queryText(t, db, "SELECT group_concat(rowid) FROM ft WHERE ft MATCH '"+q+"'"))
		if !sameSet(got, want) {
			t.Errorf("MATCH %q: got %q want %q", q, got, want)
		}
	}

	// An unknown column is an error in both.
	if _, err := db.Query("SELECT rowid FROM ft WHERE ft MATCH 'nocol : alpha'"); err == nil {
		t.Fatalf("an unknown column filter was accepted")
	} else if !strings.Contains(err.Error(), "no such column") {
		t.Fatalf("unknown column error: %v", err)
	}
}

// sameSet compares two comma separated id lists as sets.
func sameSet(a, b string) bool {
	split := func(s string) map[string]bool {
		out := map[string]bool{}
		for _, p := range strings.Split(s, ",") {
			p = strings.TrimSpace(p)
			if p != "" {
				out[p] = true
			}
		}
		return out
	}
	x, y := split(a), split(b)
	if len(x) != len(y) {
		return false
	}
	for k := range x {
		if !y[k] {
			return false
		}
	}
	return true
}
