package sqlite

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// resetFTSStats clears the counters the index filter keeps for the tests.
func resetFTSStats(db *DB) {
	db.ftsStats = ftsStats{}
}

// Every commit rebuilds the inverted index, so a search never sees a stale one
// and a single word is answered from the index rather than by scanning.
func TestFTSIndexMaintained(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "i.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	for _, st := range []string{
		"CREATE VIRTUAL TABLE ft USING fts5(body)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<2000) " +
			"INSERT INTO ft SELECT CASE WHEN i=5 THEN 'rare one' WHEN i=1500 THEN 'rare two' ELSE 'common text '||i END FROM n",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	resetFTSStats(db)
	if got := queryText(t, db, "SELECT rowid FROM ft WHERE ft MATCH 'rare' ORDER BY rowid"); got != "5\n1500" {
		t.Fatalf("rare rows: %q", got)
	}
	if !db.ftsStats.used || db.ftsStats.scanned != 2 {
		t.Fatalf("the index did not narrow the scan: used=%v scanned=%d", db.ftsStats.used, db.ftsStats.scanned)
	}
	// One row written on its own updates the index too.
	if _, err := db.Exec("INSERT INTO ft VALUES('rare three')"); err != nil {
		t.Fatal(err)
	}
	resetFTSStats(db)
	if got := queryText(t, db, "SELECT rowid FROM ft WHERE ft MATCH 'rare' ORDER BY rowid"); got != "5\n1500\n2001" {
		t.Fatalf("rare rows after insert: %q", got)
	}
	if !db.ftsStats.used || db.ftsStats.scanned != 3 {
		t.Fatalf("a single insert left the index stale: used=%v scanned=%d", db.ftsStats.used, db.ftsStats.scanned)
	}
	// A delete is reflected immediately.
	if _, err := db.Exec("DELETE FROM ft WHERE rowid=1500"); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT rowid FROM ft WHERE ft MATCH 'rare' ORDER BY rowid"); got != "5\n2001" {
		t.Fatalf("rare rows after delete: %q", got)
	}
}

// The database file this engine writes is a database the C library reads: the
// same shadow tables, the same index, and a passing integrity check.
func TestFTSFileIsCCompatible(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	for _, st := range []string{
		"CREATE VIRTUAL TABLE ft USING fts5(title, body)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1200) " +
			"INSERT INTO ft SELECT 'title '||i, CASE WHEN i%100=0 THEN 'rare hundred '||i ELSE 'common body '||i END FROM n",
		"CREATE VIRTUAL TABLE tri USING fts5(body, tokenize='trigram')",
		"INSERT INTO tri VALUES('alpha beta'),('gamma delta')",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, q := range []struct{ table, pat string }{
		{"ft", "rare"}, {"ft", "common"}, {"ft", "body"}, {"ft", "601"},
		{"ft", `"common body"`}, {"ft", "title:800"}, {"tri", "bet"},
	} {
		script += "SELECT '" + q.table + ":" + q.pat + "', count(*) FROM " + q.table + " WHERE " + q.table + " MATCH '" + q.pat + "';\n"
	}
	script += "SELECT 'docs', count(*) FROM ft_content;\nPRAGMA integrity_check;\n"
	got := runSQLite(t, path, script)
	want := "ft:rare|12\nft:common|1188\nft:body|1188\nft:601|1\n" +
		"ft:\"common body\"|1188\nft:title:800|1\ntri:bet|1\ndocs|1200\nok\n"
	if got != want {
		t.Fatalf("the C library answered %q, want %q", got, want)
	}
	// The shadow tables are the ones the C library names, and the dump does not
	// carry them.
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	names := queryText(t, db, "SELECT group_concat(name) FROM sqlite_master WHERE name LIKE 'ft%'")
	for _, want := range []string{"ft_content", "ft_data", "ft_idx", "ft_docsize", "ft_config"} {
		if !strings.Contains(names, want) {
			t.Fatalf("sqlite_master has %q, missing %s", names, want)
		}
	}
	var dump strings.Builder
	if err := db.Dump(&dump, nil); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"ft_data", "ft_idx", "ft_docsize", "ft_config"} {
		if strings.Contains(dump.String(), bad) {
			t.Fatalf("the dump carries %s", bad)
		}
	}
}

// A transaction that only adds documents grows the index by a segment; the
// index is rebuilt into one segment when the limit is reached. The C library
// reads the file at each step.
func TestFTSIndexAppendsSegments(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	for _, st := range []string{
		"CREATE VIRTUAL TABLE ft USING fts5(body)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<200) INSERT INTO ft SELECT 'common '||i FROM n",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	segments := func() int {
		tab, err := db.tableLookup("ft")
		if err != nil {
			t.Fatal(err)
		}
		st, err := db.fts5ReadStructure(tab)
		if err != nil {
			t.Fatalf("structure: %v", err)
		}
		if len(st.levelSegs) != 1 {
			t.Fatalf("%d levels", len(st.levelSegs))
		}
		return len(st.levelSegs[0])
	}
	if got := segments(); got != 1 {
		t.Fatalf("%d segments after the bulk insert, want 1", got)
	}
	// Single row inserts append one segment each.
	for i := 0; i < 3; i++ {
		if _, err := db.Exec("INSERT INTO ft VALUES('appended " + strconv.Itoa(i) + "')"); err != nil {
			t.Fatal(err)
		}
		if got, want := segments(), 2+i; got != want {
			t.Fatalf("%d segments after %d appends, want %d", got, i+1, want)
		}
	}
	if got := runSQLite(t, path, "SELECT count(*) FROM ft WHERE ft MATCH 'appended';\nPRAGMA integrity_check;\n"); got != "3\nok\n" {
		t.Fatalf("C answered %q", got)
	}
	// Past the limit the two smallest segments are merged and the append runs again, so
	// the count stays at the limit and no full rebuild happens.
	rebuilds := db.ftsRebuilds.Load()
	extra := ftsMaxSegments + 12
	for i := 0; i < extra; i++ {
		if _, err := db.Exec("INSERT INTO ft VALUES('more " + strconv.Itoa(i) + "')"); err != nil {
			t.Fatal(err)
		}
		if got := segments(); got > ftsMaxSegments {
			t.Fatalf("%d segments, past the limit of %d", got, ftsMaxSegments)
		}
	}
	if got := db.ftsRebuilds.Load() - rebuilds; got > 1 {
		t.Fatalf("%d full rebuilds past the segment budget, want at most 1", got)
	}
	want := strconv.Itoa(3 + extra)
	if got := runSQLite(t, path, "SELECT count(*) FROM ft WHERE ft MATCH 'appended OR more';\nPRAGMA integrity_check;\n"); got != want+"\nok\n" {
		t.Fatalf("C answered %q after the merge, want %q", got, want)
	}
	if got := queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'common'"); got != "200" {
		t.Fatalf("common after the merge: %q", got)
	}
}

// optimize compacts an index that grew by segments into one segment.
func TestFTSOptimizeCompacts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "o.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	for _, st := range []string{
		"CREATE VIRTUAL TABLE ft USING fts5(body)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<50) INSERT INTO ft SELECT 'common '||i FROM n",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	segments := func() int {
		st, err := db.fts5ReadStructure(mustTable(t, db, "ft"))
		if err != nil {
			t.Fatalf("structure: %v", err)
		}
		return len(st.levelSegs[0])
	}
	for i := 0; i < 3; i++ {
		if _, err := db.Exec("INSERT INTO ft VALUES('added " + strconv.Itoa(i) + "')"); err != nil {
			t.Fatal(err)
		}
	}
	if got := segments(); got != 4 {
		t.Fatalf("%d segments before optimize, want 4", got)
	}
	if _, err := db.Exec("INSERT INTO ft(ft) VALUES('optimize')"); err != nil {
		t.Fatal(err)
	}
	if got := segments(); got != 1 {
		t.Fatalf("%d segments after optimize, want 1", got)
	}
	if got := queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'added'"); got != "3\n" && got != "3" {
		t.Fatalf("added after optimize: %q", got)
	}
	if got := runSQLite(t, path, "SELECT count(*) FROM ft WHERE ft MATCH 'common';\nPRAGMA integrity_check;\n"); got != "50\nok\n" {
		t.Fatalf("C answered %q", got)
	}
}
