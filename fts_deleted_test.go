package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// A document the C library deleted is written as a deleted entry in the index,
// so a reader must drop it: the vocabulary and the search must not see it.
func TestFTSIndexDeletedDocs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "d.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE ft USING fts5(body);\n"+
		"INSERT INTO ft VALUES('alpha beta'),('alpha gamma'),('delta alpha'),('epsilon'),('alpha zeta');\n"+
		"DELETE FROM ft WHERE rowid IN (2,4);\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tab, err := db.tableLookup("ft")
	if err != nil {
		t.Fatal(err)
	}
	idx, err := db.fts5ReadIndex(tab)
	if err != nil {
		t.Fatal(err)
	}
	if idx.docs != 3 {
		t.Fatalf("%d documents, want 3", idx.docs)
	}
	want := map[string][]int64{
		"alpha": {1, 3, 5},
		"beta":  {1},
		"delta": {3},
		"zeta":  {5},
	}
	if len(idx.terms) != len(want) {
		t.Fatalf("%d terms, want %d: %v", len(idx.terms), len(want), idx.terms)
	}
	for term, ids := range want {
		got := idx.terms[term]
		if len(got) != len(ids) {
			t.Fatalf("term %q: %v, want %v", term, got, ids)
		}
		for i := range ids {
			if got[i] != ids[i] {
				t.Fatalf("term %q: %v, want %v", term, got, ids)
			}
		}
	}
	for _, q := range []string{"alpha", "beta", "epsilon", "gamma"} {
		ours := strings.TrimSpace(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH '"+q+"'"))
		c := strings.TrimSpace(runSQLite(t, path, "SELECT count(*) FROM ft WHERE ft MATCH '"+q+"';"))
		if ours != c {
			t.Errorf("MATCH %q: ours %q, C %q", q, ours, c)
		}
	}
}

// A contentless table answers its searches from the index alone, so a deleted
// document must vanish there too.
func TestFTSContentlessDeletedDocs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "l.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE cl USING fts5(body, content='');\n"+
		"INSERT INTO cl(rowid, body) VALUES(1,'alpha beta'),(2,'alpha gamma'),(3,'delta alpha'),(4,'alpha zeta');\n"+
		"INSERT INTO cl(cl, rowid, body) VALUES('delete', 2, 'alpha gamma'), ('delete', 4, 'alpha zeta');\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := strings.TrimSpace(queryText(t, db, "SELECT count(*) FROM cl")); got != "2" {
		t.Fatalf("%s documents, want 2", got)
	}
	for _, c := range []struct{ q, want string }{
		{"alpha", "2"},
		{"delta", "1"},
		{"gamma", "0"},
		{"zeta", "0"},
	} {
		ours := strings.TrimSpace(queryText(t, db, "SELECT count(*) FROM cl WHERE cl MATCH '"+c.q+"'"))
		if ours != c.want {
			t.Errorf("MATCH %q: %s, want %s", c.q, ours, c.want)
		}
		cOnes := strings.TrimSpace(runSQLite(t, path, "SELECT count(*) FROM cl WHERE cl MATCH '"+c.q+"';"))
		if ours != cOnes {
			t.Errorf("MATCH %q: ours %s, C %s", c.q, ours, cOnes)
		}
	}
}

// A contentless table has no text, so its tokens come from the index positions:
// a phrase, a column filter and an anchor must answer exactly as the C library
// does.
func TestFTSContentlessPhrases(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE cl USING fts5(a, b, content='');\n"+
		"INSERT INTO cl(rowid, a, b) VALUES(1,'alpha beta','gamma'),(2,'beta alpha','alpha'),(3,'delta','alpha beta gamma');\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`"alpha beta"`,
		`"beta alpha"`,
		"a : alpha",
		"b : alpha",
		"^beta",
		"a : ^alpha",
		"alpha AND beta",
		"alpha NOT beta",
		`"alpha beta" OR "beta alpha"`,
		"gamma AND alpha",
	} {
		oursCount := strings.TrimSpace(queryText(t, db, "SELECT count(*) FROM cl WHERE cl MATCH '"+q+"'"))
		c := strings.TrimSpace(runSQLite(t, path, "SELECT count(*) FROM cl WHERE cl MATCH '"+q+"';"))
		if oursCount != c {
			t.Errorf("MATCH %q: ours %s, C %s", q, oursCount, c)
		}
		// The matching rows themselves, not only their number.
		oursRows := strings.TrimSpace(queryText(t, db, "SELECT group_concat(rowid) FROM cl WHERE cl MATCH '"+q+"'"))
		cRows := strings.TrimSpace(runSQLite(t, path, "SELECT group_concat(rowid) FROM cl WHERE cl MATCH '"+q+"';"))
		if oursRows != cRows {
			t.Errorf("MATCH %q rows: ours %q, C %q", q, oursRows, cRows)
		}
	}
}
