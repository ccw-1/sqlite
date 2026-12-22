package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

// Review finding P2: once a full text table held enough segments the append path
// refused and every write rebuilt the whole inverted index, so a one-document-per-
// transaction load was quadratic. A rebuild now sizes its batches to leave room for
// appends, and the segment budget is larger, so the rebuild happens once per budget
// rather than once per document.
func TestFTSAppendDoesNotRebuildEveryWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seg.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	mustExecT(t, db, "CREATE VIRTUAL TABLE ft USING fts5(body)")
	st, err := db.Prepare("INSERT INTO ft(body) VALUES(?)")
	if err != nil {
		t.Fatal(err)
	}
	before := db.ftsRebuilds.Load()
	const docs = 64
	for i := 0; i < docs; i++ {
		if _, err := st.Exec("document " + strconv.Itoa(i) + " alpha beta"); err != nil {
			t.Fatal(err)
		}
	}
	if got := db.ftsRebuilds.Load() - before; got > docs/8 {
		t.Fatalf("%d documents caused %d index rebuilds, want at most %d", docs, got, docs/8)
	}
	// Documents in early and late segments are both found.
	for _, term := range []string{"document", "alpha", "beta"} {
		if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH '"+term+"'")); got != strconv.Itoa(docs) {
			t.Errorf("MATCH %q found %q rows, want %d", term, got, docs)
		}
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'document AND alpha'")); got != strconv.Itoa(docs) {
		t.Errorf("MATCH on two terms found %q rows", got)
	}
	// A phrase that spans the whole table still answers, and a document's text is
	// intact.
	if got := trimRows(queryText(t, db, "SELECT body FROM ft WHERE ft MATCH 'document' ORDER BY rowid DESC LIMIT 1")); got != "document "+strconv.Itoa(docs-1)+" alpha beta" {
		t.Errorf("last document = %q", got)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity: %s", got)
	}
	// A delete and an update still rebuild (the documented remaining limit), and the
	// index agrees with the content afterwards.
	if _, err := db.Exec("DELETE FROM ft WHERE rowid = 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE ft SET body = 'changed alpha' WHERE rowid = 2"); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'changed'")); got != "1" {
		t.Errorf("after update, MATCH 'changed' found %q rows", got)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity after delete and update: %s", got)
	}
}
