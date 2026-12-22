package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

// A full text table written by this engine transfers into a database the C
// library reads: documents, sizes and the index all move.
func TestFTSTransferToCFormat(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	db, err := Create(src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{
		"CREATE VIRTUAL TABLE ft USING fts5(title, body)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<300) " +
			"INSERT INTO ft SELECT 'title '||i, CASE WHEN i=7 THEN 'rare seven' WHEN i=150 THEN 'rare middle' ELSE 'common body '||i END FROM n",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	tab, err := db.tableLookup("ft")
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst.db")
	out, err := Create(dst, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.TransferFTS(out, tab.Name); err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// The C library reads, searches and validates the copy.
	var script string
	for _, q := range []string{"rare", "common", "body", "title", "1", "150", `"common body"`, "title:150"} {
		script += "SELECT '" + q + "', count(*) FROM ft WHERE ft MATCH '" + q + "';\n"
	}
	script += "SELECT 'rows', count(*) FROM ft_content;\n"
	script += "PRAGMA integrity_check;\n"
	got := runSQLite(t, dst, script)
	want := "rare|2\ncommon|298\nbody|298\ntitle|300\n1|1\n150|1\n\"common body\"|298\ntitle:150|1\nrows|300\nok\n"
	if got != want {
		t.Fatalf("C answered %q, want %q", got, want)
	}
	// This engine reads the copy through its C format reader too.
	rd, err := Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	for _, c := range []struct{ q, want string }{
		{"SELECT count(*) FROM ft WHERE ft MATCH 'rare'", "2"},
		{"SELECT count(*) FROM ft WHERE ft MATCH 'common'", "298"},
		{"SELECT count(*) FROM ft WHERE ft MATCH '1'", "1"},
		{"SELECT body FROM ft WHERE ft MATCH 'seven' AND rowid=7", "rare seven"},
	} {
		if got := queryText(t, rd, c.q); got != c.want+"\n" && got != c.want {
			t.Errorf("%s: got %q want %q", c.q, got, c.want)
		}
	}
}

// A contentless or external content table has no text of its own to copy.
func TestFTSTransferRefusals(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "r.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, st := range []string{
		"CREATE VIRTUAL TABLE cl USING fts5(body, content='')",
		"CREATE TABLE docs(id INTEGER PRIMARY KEY, txt TEXT)",
		"CREATE VIRTUAL TABLE ext USING fts5(txt, content='docs')",
		"CREATE TABLE plain(a)",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	dst, err := Create(filepath.Join(dir, "d.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	for _, name := range []string{"cl", "ext", "plain", "missing"} {
		if err := db.TransferFTS(dst, name); err == nil {
			t.Fatalf("%s transferred", name)
		}
	}
	_ = strconv.Itoa
}

// A table large enough for several segments transfers, and the C library finds
// terms from the first, a middle and the last segment.
func TestFTSTransferMultipleSegments(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	db, err := Create(src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{
		"CREATE VIRTUAL TABLE ft USING fts5(body)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1200) " +
			"INSERT INTO ft SELECT CASE WHEN i%100=0 THEN 'rare hundred '||i ELSE 'common word'||i END FROM n",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	tab, err := db.tableLookup("ft")
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst.db")
	out, err := Create(dst, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.TransferFTS(out, tab.Name); err != nil {
		t.Fatalf("transfer: %v", err)
	}
	out.Close()
	db.Close()

	rd, err := Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	st, err := rd.fts5ReadStructure(mustTable(t, rd, "ft"))
	if err != nil {
		t.Fatalf("structure: %v", err)
	}
	if len(st.levelSegs) != 1 || len(st.levelSegs[0]) < 2 {
		t.Fatalf("structure has %v segments, want several", st.levelSegs)
	}
	segs := len(st.levelSegs[0])
	rd.Close()

	// One term from the first, one from the middle and one from the last
	// segment, plus a term that appears in all of them.
	var script string
	// Documents 100, 200 and so on say "rare" instead, so 600 and 1200 are not
	// word terms.
	for _, q := range []string{"word1", "word601", "word1199", "common", "rare"} {
		script += "SELECT '" + q + "', count(*) FROM ft WHERE ft MATCH '" + q + "';\n"
	}
	script += "PRAGMA integrity_check;\n"
	got := runSQLite(t, dst, script)
	want := "word1|1\nword601|1\nword1199|1\ncommon|1188\nrare|12\nok\n"
	if got != want {
		t.Fatalf("C answered %q with %d segments, want %q", got, segs, want)
	}
}

func mustTable(t *testing.T, db *DB, name string) *Table {
	t.Helper()
	tab, err := db.tableLookup(name)
	if err != nil || tab == nil {
		t.Fatalf("table %s: %v", name, err)
	}
	return tab
}

// Every full text table of a database transfers, including one with its own
// tokenizer, and the C library searches both.
func TestFTSTransferAll(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	db, err := Create(src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{
		"CREATE VIRTUAL TABLE ft USING fts5(title, body)",
		"CREATE VIRTUAL TABLE tri USING fts5(body, tokenize='trigram')",
		"CREATE TABLE plain(a)",
		"INSERT INTO plain VALUES(1)",
		"INSERT INTO ft VALUES('one','the quick brown fox'),('two','lazy dog')",
		"INSERT INTO tri VALUES('abcabd'),('bcdabc')",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	dst := filepath.Join(dir, "dst.db")
	out, err := Create(dst, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.TransferAllFTS(out); err != nil {
		t.Fatalf("transfer all: %v", err)
	}
	out.Close()
	db.Close()
	var script string
	for _, q := range []struct{ table, pat string }{
		{"ft", "quick"}, {"ft", `"brown fox"`}, {"ft", "title:two"},
		{"tri", "abcab"}, {"tri", "bcdabc"},
	} {
		script += "SELECT '" + q.table + ":" + q.pat + "', count(*) FROM " + q.table + " WHERE " + q.table + " MATCH '" + q.pat + "';\n"
	}
	script += "PRAGMA integrity_check;\n"
	got := runSQLite(t, dst, script)
	want := "ft:quick|1\nft:\"brown fox\"|1\nft:title:two|1\ntri:abcab|1\ntri:bcdabc|1\nok\n"
	if got != want {
		t.Fatalf("C answered %q, want %q", got, want)
	}
	// The destination holds no copies of the plain table.
	if got := runSQLite(t, dst, "SELECT count(*) FROM sqlite_master WHERE name='plain';\n"); got != "0\n" {
		t.Fatalf("plain table was copied: %q", got)
	}
}
