package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestFTSContentRowidColumn reads an external content table the C library created whose
// content_rowid names an INTEGER column rather than the rowid. The C library accepts any
// integer column there, and such a table used to be unreadable here: the document ids come
// from that column, not from the row.
func TestFTSContentRowidColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cri.db")
	runSQLite(t, path, "CREATE TABLE docs(rid INTEGER PRIMARY KEY, id INTEGER, txt TEXT);\n"+
		"INSERT INTO docs VALUES(10,7,'alpha beta'),(11,8,'gamma alpha');\n"+
		"CREATE VIRTUAL TABLE ext USING fts5(txt, content='docs', content_rowid='id');\n"+
		"INSERT INTO ext(ext) VALUES('rebuild');\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	want := "7|alpha beta\n8|gamma alpha"
	if got := trimRows(queryText(t, db, "SELECT rowid, txt FROM ext ORDER BY rowid")); got != want {
		t.Fatalf("rows:\n%s\nwant:\n%s", got, want)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ext WHERE ext MATCH 'alpha'")); got != "2" {
		t.Fatalf("match count = %q", got)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ext WHERE ext MATCH 'beta'")); got != "1" {
		t.Fatalf("beta count = %q", got)
	}
	// Writing such a table is refused with a reason: this engine's rebuild takes the
	// document id from the content row it scans.
	_, err = db.Exec("INSERT INTO ext(ext) VALUES('rebuild')")
	if err == nil {
		t.Fatalf("a rebuild of a content_rowid column table was accepted")
	}
	// Either this engine's reason (the document id comes from the row it scans) or the
	// guard that refuses a write to a table the C library created is a correct refusal.
	if !strings.Contains(err.Error(), "content_rowid") && !strings.Contains(err.Error(), "another SQLite build") {
		t.Fatalf("the refusal does not explain itself: %v", err)
	}
	// The C library does not validate the name at CREATE (it accepts a TEXT column, and a
	// name that does not exist), so neither does this engine: refusing would make a schema
	// the C library accepts unreadable here.
	mustExecT(t, db, "INSERT INTO docs VALUES(12,9,'delta')")
	if _, err := db.Exec("CREATE VIRTUAL TABLE bad USING fts5(txt, content='docs', content_rowid='txt')"); err != nil {
		t.Fatalf("a content_rowid naming a TEXT column was refused at CREATE: %v", err)
	}
	if _, err := db.Exec("CREATE VIRTUAL TABLE bad2 USING fts5(txt, content='docs', content_rowid='nope')"); err != nil {
		t.Fatalf("a content_rowid naming a missing column was refused at CREATE: %v", err)
	}
	// A rowid alias, or ROWID itself, still works and is written.
	mustExecT(t, db, "CREATE VIRTUAL TABLE ok USING fts5(txt, content='docs', content_rowid='rid')")
	if _, err := db.Exec("INSERT INTO ok(ok) VALUES('rebuild')"); err != nil {
		t.Fatalf("a rebuild with content_rowid naming the rowid alias: %v", err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ok WHERE ok MATCH 'alpha'")); got != "2" {
		t.Fatalf("rowid-alias table match count = %q", got)
	}
}
