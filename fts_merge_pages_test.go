package sqlite

import (
	"fmt"
	"path/filepath"
	"testing"
)

// ftsStructurePages lists the segment pages a structure declares.
func ftsStructurePages(s *fts5Structure) []int64 {
	var out []int64
	for _, lvl := range s.levelSegs {
		for _, sg := range lvl {
			for pg := sg.firstPg; pg <= sg.lastPg; pg++ {
				out = append(out, int64(fts5SegmentRowid(sg.id, pg)))
			}
		}
	}
	return out
}

// TestFTSMergeKeepsEveryPage inserts one document per transaction past the
// segment budget, so the narrow merge runs many times, and checks that every page
// the structure declares is still in %_data. The merge used to rewrite the merged
// page in place under an existing segment id, and when the merged page's length
// changed that update went through the overflow-page path and lost the row: the
// structure then pointed at a segment page that no longer existed, which the next
// merge reported as corruption and which the C library rejects.
func TestFTSMergeKeepsEveryPage(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("1500 single-document transactions")
	}
	path := filepath.Join(t.TempDir(), "mp.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	// The test is about the index's page bookkeeping, not durability: a thousand separate
	// commits at synchronous=2 spend most of their time in fsync.
	mustExecT(t, db, "PRAGMA synchronous=OFF")
	// The test is about the index's page bookkeeping, and the C library checks the file it
	// leaves, so the journal only costs time: 1400 commits took 21 seconds with a journal
	// file beside the database and 10 with the journal in memory.
	mustExecT(t, db, "PRAGMA journal_mode=MEMORY")
	mustExecT(t, db, "CREATE VIRTUAL TABLE ft USING fts5(a)")
	tab, err := db.Table("ft")
	if err != nil {
		t.Fatal(err)
	}
	st, err := db.Prepare("INSERT INTO ft(a) VALUES(?)")
	if err != nil {
		t.Fatal(err)
	}
	// The leak this pins appeared at the 1337th single-document transaction, so the
	// run has to pass that; it costs about 35 seconds, which is why the checks are
	// spaced out and the test is skipped in -short.
	const docs = 1400
	before := db.ftsMerges.Load()
	for i := 0; i < docs; i++ {
		if _, err := st.Exec("alpha"); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
		if i%350 != 0 && i != docs-1 {
			continue
		}
		s, err := db.fts5ReadStructure(tab)
		if err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for _, rowid := range ftsStructurePages(s) {
			if _, ok, err := tx.Get(ftsDataName("ft"), rowid); err != nil {
				tx.Rollback()
				t.Fatalf("insert %d: %v", i, err)
			} else if !ok {
				tx.Rollback()
				t.Fatalf("insert %d: the structure declares %d, which is not in %s_data", i, rowid, "ft")
			}
		}
		tx.Rollback()
	}
	if got := db.ftsMerges.Load() - before; got < docs/50 {
		t.Fatalf("%d merges over %d documents, want at least %d", got, docs, docs/50)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'alpha'")); got != fmt.Sprint(docs) {
		t.Fatalf("count = %q, want %d", got, docs)
	}
	// The C library reads the merged index and agrees.
	db.Close()
	if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM ft WHERE ft MATCH 'alpha';"); got != fmt.Sprintf("ok\n%d\n", docs) {
		t.Fatalf("C answered %q", got)
	}
}

// TestFTSMergeRecoversSplitPositionLists merges a segment whose doclists cross
// page boundaries. The decoder must recover the split position lists from
// continuation pages, and the merged segment must keep every position.
func TestFTSMergeRecoversSplitPositionLists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "splitmerge.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "PRAGMA synchronous=OFF")
	mustExecT(t, db, "PRAGMA journal_mode=MEMORY")
	mustExecT(t, db, "CREATE VIRTUAL TABLE ft USING fts5(body)")
	mustExecT(t, db, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<3000) "+
		"INSERT INTO ft SELECT 'common token '||i FROM n")
	mustExecT(t, db, "INSERT INTO ft VALUES('common tail')")
	tab, err := db.Table("ft")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	merged, err := tx.ftsMergeSegments(tab)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if !merged {
		tx.Rollback()
		t.Fatal("the two segments were not merged")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	positions := 0
	for _, term := range leafTerms(t, db, tab) {
		if term.positionsSkipped != 0 {
			t.Errorf("term %q skipped %d split positions", term.term, term.positionsSkipped)
		}
		if len(term.docs) != len(term.rowids) {
			t.Errorf("term %q has %d rowids but %d decoded docs", term.term, len(term.rowids), len(term.docs))
		}
		for _, d := range term.docs {
			positions += len(d.col)
		}
	}
	if got := queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'common'"); got != "3001" {
		t.Fatalf("match count = %q", got)
	}
	db.Close()
	out := runSQLite(t, path, "PRAGMA integrity_check;\n"+
		"CREATE VIRTUAL TABLE v USING fts5vocab(ft, 'instance');\n"+
		"SELECT count(*) FROM v;\n"+
		"SELECT count(*) FROM ft WHERE ft MATCH 'common';")
	want := "ok\n" + fmt.Sprint(positions) + "\n3001\n"
	if out != want {
		t.Fatalf("C answered %q, want %q", out, want)
	}
}
