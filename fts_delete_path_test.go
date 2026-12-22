package sqlite

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// ftsIndexLines renders a table's logical index as sorted "term -> doc:positions"
// lines, so two writers can be compared term by term.
func ftsIndexLines(t *testing.T, db *DB, name string) []string {
	t.Helper()
	tab, err := db.Table(name)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := db.fts5ReadIndex(tab)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var terms []string
	for term := range idx.pos {
		terms = append(terms, term)
	}
	sort.Strings(terms)
	out := make([]string, 0, len(terms))
	for _, term := range terms {
		var b strings.Builder
		b.WriteString(term)
		b.WriteString(" =")
		for _, d := range idx.pos[term] {
			fmt.Fprintf(&b, " %d:", d.rowid)
			for i := range d.col {
				fmt.Fprintf(&b, "%d/%d,", d.col[i], d.off[i])
			}
		}
		out = append(out, b.String())
	}
	return out
}

// ftsFillOnePerTransaction creates a two-column table with one document per
// transaction, which leaves many small segments: their term lists are each sorted
// but a merge has to sort the result, and an unsorted page makes the C library
// miss every term after the first on it.
func ftsFillOnePerTransaction(t *testing.T, db *DB, docs int) {
	t.Helper()
	mustExecT(t, db, "CREATE VIRTUAL TABLE ft USING fts5(title, body)")
	st, err := db.Prepare("INSERT INTO ft(title, body) VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < docs; i++ {
		if _, err := st.Exec(fmt.Sprintf("title %d", i), fmt.Sprintf("body alpha%d beta gamma", i)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestFTSDeletePathsAgree deletes a document with the postings rewrite and with a
// full rebuild and requires the same logical index from both, and a file the C
// library validates and can search.
func TestFTSDeletePathsAgree(t *testing.T) {
	t.Parallel()
	const docs = 120
	build := func(t *testing.T, name string, drop bool) (*DB, string) {
		path := filepath.Join(t.TempDir(), name)
		db, err := Create(path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		// One document per transaction at synchronous=2 is mostly fsync; this test compares
		// the two delete paths, so durability is not what it needs.
		mustExecT(t, db, "PRAGMA synchronous=OFF")
		ftsFillOnePerTransaction(t, db, docs)
		db.ftsPostingsDrop = drop
		_, err = db.Exec("DELETE FROM ft WHERE rowid = 1")
		if err != nil {
			t.Fatalf("%s: delete: %v", name, err)
		}
		return db, path
	}
	rewrite, rewritePath := build(t, "rewrite.db", true)
	rebuild, _ := build(t, "rebuild.db", false)
	want := ftsIndexLines(t, rebuild, "ft")
	got := ftsIndexLines(t, rewrite, "ft")
	if len(got) != len(want) {
		t.Fatalf("the rewrite has %d terms, a rebuild %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("term %d differs:\n rewrite %s\n rebuild %s", i, got[i], want[i])
		}
	}
	if got := trimRows(queryText(t, rewrite, "SELECT count(*) FROM ft WHERE ft MATCH 'beta'")); got != fmt.Sprint(docs-1) {
		t.Fatalf("beta found %q rows, want %d", got, docs-1)
	}
	// The C library reads the rewritten index: it validates it and finds the
	// terms that used to be unreachable past an unsorted page.
	for _, term := range []string{"beta", "gamma", "title", "119", "alpha119"} {
		if got := runSQLite(t, rewritePath, "SELECT count(*) FROM ft WHERE ft MATCH '"+term+"';"); got == "0\n" || got == "" {
			t.Errorf("C found no rows for %q", term)
		}
	}
	if got := runSQLite(t, rewritePath, "PRAGMA integrity_check;"); got != "ok\n" {
		t.Errorf("C integrity_check = %q", got)
	}
}

// TestFTSDeleteRewritesManyDocuments drops several documents in one statement,
// which the rewrite has to find in every doclist of every segment.
func TestFTSDeleteRewritesManyDocuments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "many.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	mustExecT(t, db, "PRAGMA synchronous=OFF")
	ftsFillOnePerTransaction(t, db, 90)
	if _, err := db.Exec("DELETE FROM ft WHERE rowid % 7 = 0"); err != nil {
		t.Fatal(err)
	}
	want := 90 - 12 // rowids 7, 14, ..., 84
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft")); got != fmt.Sprint(want) {
		t.Fatalf("row count = %q, want %d", got, want)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'gamma'")); got != fmt.Sprint(want) {
		t.Fatalf("gamma found %q rows, want %d", got, want)
	}
	db.Close()
	if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM ft WHERE ft MATCH 'beta';"); got != fmt.Sprintf("ok\n%d\n", want) {
		t.Fatalf("C answered %q", got)
	}
}
