package sqlite

import (
	"path/filepath"
	"testing"
)

// A full text table written by another SQLite build keeps its documents in
// %_content (or an external content table). This engine reads those documents and
// matches against the C index. A plain table's text lives in %_content, so the
// index can be rebuilt here and the table can be written.
func TestReadCFormatFTS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE ft USING fts5(body);\nINSERT INTO ft VALUES('alpha beta'),('gamma alpha delta');\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := queryText(t, db, "SELECT rowid, body FROM ft ORDER BY rowid"); got != "1|alpha beta\n2|gamma alpha delta" {
		t.Fatalf("rows: %q", got)
	}
	if got := queryText(t, db, "SELECT body FROM ft WHERE ft MATCH 'alpha' ORDER BY rowid"); got != "alpha beta\ngamma alpha delta" {
		t.Fatalf("match: %q", got)
	}
	if got := queryText(t, db, "SELECT body FROM ft WHERE ft MATCH 'beta'"); got != "alpha beta" {
		t.Fatalf("match beta: %q", got)
	}
	if got := queryText(t, db, "SELECT highlight(ft, 0, '[', ']') FROM ft WHERE ft MATCH 'alpha' ORDER BY rowid"); got != "[alpha] beta\ngamma [alpha] delta" {
		t.Fatalf("highlight: %q", got)
	}
	if got := queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'alpha' AND bm25(ft) < 0"); got != "2" {
		t.Fatalf("bm25: %q", got)
	}
	// A plain table keeps its text in %_content, so a write is accepted and the C
	// library reads the result; TestFTSWriteToCFile checks that in full.
	if _, err := db.Exec("INSERT INTO ft VALUES('new row')"); err != nil {
		t.Fatalf("write to a plain full text table written by C was refused: %v", err)
	}
	if got := queryText(t, db, "SELECT body FROM ft ORDER BY rowid"); got != "alpha beta\ngamma alpha delta\nnew row" {
		t.Fatalf("rows after the write: %q", got)
	}
}

// An external content table written by C reads its documents from the content
// table.
func TestReadCFormatExternalFTS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "e.db")
	runSQLite(t, path, "CREATE TABLE docs(id INTEGER PRIMARY KEY, txt TEXT);\n"+
		"INSERT INTO docs VALUES(1,'red green'),(2,'green blue');\n"+
		"CREATE VIRTUAL TABLE ext USING fts5(txt, content='docs', content_rowid='id');\n"+
		"INSERT INTO ext(ext) VALUES('rebuild');\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := queryText(t, db, "SELECT txt FROM ext ORDER BY rowid"); got != "red green\ngreen blue" {
		t.Fatalf("rows: %q", got)
	}
	if got := queryText(t, db, "SELECT txt FROM ext WHERE ext MATCH 'green' ORDER BY rowid"); got != "red green\ngreen blue" {
		t.Fatalf("match: %q", got)
	}
	if got := queryText(t, db, "SELECT txt FROM ext WHERE ext MATCH 'blue'"); got != "green blue" {
		t.Fatalf("match blue: %q", got)
	}
}

// A contentless table has no documents, so its rows come from the index: one
// NULL row per document, and MATCH answers from the term bags the index holds.
func TestReadCFormatContentlessFTS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "l.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE cl USING fts5(body, content='');\n"+
		"INSERT INTO cl VALUES('x y'),('y z');\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := queryText(t, db, "SELECT count(*) FROM cl"); got != "2\n" && got != "2" {
		t.Fatalf("documents: %q", got)
	}
	if got := queryText(t, db, "SELECT count(*) FROM cl WHERE cl MATCH 'x'"); got != "1\n" && got != "1" {
		t.Fatalf("match x: %q", got)
	}
	if got := queryText(t, db, "SELECT count(*) FROM cl WHERE cl MATCH 'y'"); got != "2\n" && got != "2" {
		t.Fatalf("match y: %q", got)
	}
	if got := queryText(t, db, "SELECT count(*) FROM cl WHERE cl MATCH 'y AND z'"); got != "1\n" && got != "1" {
		t.Fatalf("match y AND z: %q", got)
	}
	if got := queryText(t, db, "SELECT quote(body) FROM cl ORDER BY rowid"); got != "NULL\nNULL" && got != "NULL\nNULL\n" {
		t.Fatalf("rows: %q", got)
	}
}
