package sqlite

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Beyond the segment budget the engine merges the two smallest segments instead of
// rebuilding the whole inverted index, so a one-document-per-transaction load stays
// proportional to those two segments.
func TestFTSSegmentMerge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fm.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	mustExecT(t, db, "CREATE VIRTUAL TABLE ft USING fts5(title, body)")
	st, err := db.Prepare("INSERT INTO ft(title, body) VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	// Well past the budget, so several merges happen.
	const docs = 120
	before := db.ftsRebuilds.Load()
	for i := 0; i < docs; i++ {
		if _, err := st.Exec(fmt.Sprintf("title %d", i), fmt.Sprintf("body alpha%d beta gamma", i)); err != nil {
			t.Fatal(err)
		}
	}
	// Merging the smallest pairs keeps the index at its segment budget without a rebuild
	// for a while; past that the rebuild is still the answer.
	if got := db.ftsRebuilds.Load() - before; got > docs/15 {
		t.Errorf("%d documents caused %d full rebuilds, want at most %d", docs, got, docs/15)
	}
	// Every document is still found, by a per-document term, a phrase, and two terms
	// that may now live in different segments.
	for _, i := range []int{0, 1, 77, docs - 1} {
		if got := trimRows(queryText(t, db, fmt.Sprintf("SELECT count(*) FROM ft WHERE ft MATCH 'alpha%d'", i))); got != "1" {
			t.Errorf("alpha%d found %q rows", i, got)
		}
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft")); got != strconv.Itoa(docs) {
		t.Errorf("row count = %q, want %d", got, docs)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'alpha77 AND beta'")); got != "1" {
		t.Errorf("two-term match found %q", got)
	}
	if got := trimRows(queryText(t, db, `SELECT count(*) FROM ft WHERE ft MATCH '"beta gamma"'`)); got != strconv.Itoa(docs) {
		t.Errorf("phrase match found %q rows, want %d", got, docs)
	}
	if got := trimRows(queryText(t, db, "SELECT title FROM ft WHERE ft MATCH 'alpha77'")); got != "title 77" {
		t.Errorf("title = %q", got)
	}
	// The C library reads the merged index and agrees about every query.
	c := runSQLite(t, path, strings.Join([]string{
		"PRAGMA integrity_check;",
		"SELECT count(*) FROM ft;",
		"SELECT count(*) FROM ft WHERE ft MATCH 'alpha77';",
		"SELECT count(*) FROM ft WHERE ft MATCH 'alpha77 AND beta';",
		`SELECT count(*) FROM ft WHERE ft MATCH '"beta gamma"';`,
		"SELECT title FROM ft WHERE ft MATCH 'alpha77';",
	}, "\n"))
	want := strings.Join([]string{"ok", strconv.Itoa(docs), "1", "1", strconv.Itoa(docs), "title 77", ""}, "\n")
	if c != want {
		t.Errorf("C answered:\n%s\nwant:\n%s", c, want)
	}
	// A delete still falls back to the rebuild, and the index stays consistent.
	if _, err := db.Exec("DELETE FROM ft WHERE rowid = 1"); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'alpha0'")); got != "0" {
		t.Errorf("after the delete, alpha0 found %q rows", got)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft")); got != strconv.Itoa(docs-1) {
		t.Errorf("row count after delete = %q", got)
	}
	if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM ft WHERE ft MATCH 'beta';"); got != "ok\n"+strconv.Itoa(docs-1)+"\n" {
		t.Errorf("C after the delete: %q", got)
	}
}
