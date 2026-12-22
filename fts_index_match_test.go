package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// A search over a full text table written by the C library uses the decoded
// index: a single word or prefix names the documents, and only those rows are
// read. Anything more complex keeps the content scan.
func TestFTSIndexAcceleratedMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE ft USING fts5(body);\n"+
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<2000)\n"+
		"  INSERT INTO ft SELECT CASE WHEN i=5 THEN 'rare one' WHEN i=77 THEN 'rare two'\n"+
		"    WHEN i=1500 THEN 'rare three' ELSE 'common text '||i END FROM n;\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reset := func() {
		db.ftsStats = ftsStats{}
	}

	reset()
	if got := queryText(t, db, "SELECT rowid FROM ft WHERE ft MATCH 'rare' ORDER BY rowid"); got != "5\n77\n1500" {
		t.Fatalf("rare rows: %q", got)
	}
	if !db.ftsStats.used || db.ftsStats.scanned != 3 {
		t.Fatalf("the index did not narrow the scan: used=%v scanned=%d", db.ftsStats.used, db.ftsStats.scanned)
	}
	reset()
	if got := queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'missing'"); got != "0" {
		t.Fatalf("missing count: %q", got)
	}
	if !db.ftsStats.used || db.ftsStats.scanned != 0 {
		t.Fatalf("a missing term still scanned: used=%v scanned=%d", db.ftsStats.used, db.ftsStats.scanned)
	}
	reset()
	if got := queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'comm*'"); got != "1997" {
		t.Fatalf("prefix count: %q", got)
	}
	if !db.ftsStats.used || db.ftsStats.scanned != 1997 {
		t.Fatalf("prefix did not use the index: used=%v scanned=%d", db.ftsStats.used, db.ftsStats.scanned)
	}
	// A compound query has no single-word index lookup, so it scans.
	reset()
	if got := queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'common AND text'"); got != "1997" {
		t.Fatalf("and count: %q", got)
	}
	if db.ftsStats.used {
		t.Fatalf("a compound query used the single-word index")
	}
	// Rows and values still come from the content table.
	if got := queryText(t, db, "SELECT body FROM ft WHERE ft MATCH 'rare' AND rowid=77"); got != "rare two" {
		t.Fatalf("row body: %q", got)
	}
	if got := queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'rare' AND body LIKE '%three'"); got != "1" {
		t.Fatalf("filtered count: %q", got)
	}
	_ = strings.TrimSpace
}

// A term that names more documents than the fetch limit keeps the scan.
func TestFTSIndexWideMatchScans(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wide.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE ft USING fts5(body);\n"+
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<6000)\n"+
		"  INSERT INTO ft SELECT 'common '||i FROM n;\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.ftsStats = ftsStats{}
	if got := queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'common'"); got != "6000" {
		t.Fatalf("wide count: %q", got)
	}
	if db.ftsStats.used {
		t.Fatalf("a term naming more than %d documents still fetched rows one by one", ftsIndexFetchLimit)
	}
}
