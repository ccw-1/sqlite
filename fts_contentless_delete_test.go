package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestFTSContentlessDelete covers contentless_delete=1: a contentless table that accepts
// DELETE and UPDATE. The file must have the C library's shape for the option (a per
// document origin in %_docsize and a V2 structure record), because the C library orders a
// delete against the segments by origin.
func TestFTSContentlessDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cld.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE VIRTUAL TABLE b USING fts5(body, content='', contentless_delete=1)")
	// The option needs a contentless table and a size row per document.
	if _, err := db.Exec("CREATE VIRTUAL TABLE w USING fts5(a, contentless_delete=1)"); err == nil {
		t.Fatal("contentless_delete=1 without content='' was accepted")
	}
	if _, err := db.Exec("CREATE VIRTUAL TABLE w2 USING fts5(a, content='', contentless_delete=1, columnsize=0)"); err == nil {
		t.Fatal("contentless_delete=1 with columnsize=0 was accepted")
	}
	mustExecT(t, db, "INSERT INTO b(rowid, body) VALUES(1,'alpha beta'),(2,'gamma alpha'),(3,'delta alpha')")
	for _, c := range []struct{ sql, want string }{
		{"SELECT count(*) FROM b WHERE b MATCH 'alpha'", "3"},
		{"SELECT count(*) FROM b", "3"},
		{"SELECT count(*) FROM b_docsize", "3"},
	} {
		if got := trimRows(queryText(t, db, c.sql)); got != c.want {
			t.Fatalf("before the changes, %s = %q, want %s", c.sql, got, c.want)
		}
	}
	// A delete and an update both rewrite the postings; neither needs the text.
	mustExecT(t, db, "DELETE FROM b WHERE rowid = 2")
	mustExecT(t, db, "UPDATE b SET body = 'omega alpha' WHERE rowid = 3")
	for _, c := range []struct{ sql, want string }{
		{"SELECT count(*) FROM b WHERE b MATCH 'alpha'", "2"},
		{"SELECT count(*) FROM b WHERE b MATCH 'gamma'", "0"},
		{"SELECT count(*) FROM b WHERE b MATCH 'omega'", "1"},
		{"SELECT count(*) FROM b", "2"},
		{"SELECT group_concat(id) FROM b_docsize", "1,3"},
		{"PRAGMA integrity_check", "ok"},
	} {
		if got := trimRows(queryText(t, db, c.sql)); got != c.want {
			t.Fatalf("after the changes, %s = %q, want %s", c.sql, got, c.want)
		}
	}
	db.Close()
	// The C library validates the file, and finds the same documents.
	got := runSQLite(t, path, strings.Join([]string{
		"PRAGMA integrity_check;",
		"SELECT count(*) FROM b WHERE b MATCH 'alpha';",
		"SELECT count(*) FROM b WHERE b MATCH 'gamma';",
		"SELECT group_concat(id) FROM b_docsize;",
	}, "\n")+"\n")
	if got != "ok\n2\n0\n1,3\n" {
		t.Fatalf("C answered %q", got)
	}
}

// TestFTSContentlessDeleteAcrossEngines has the C library delete from a table this engine
// created and requires both to agree afterwards. The C library writes a tombstone for it,
// which it can only apply when the origins it reads increase with the writes.
func TestFTSContentlessDeleteAcrossEngines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE VIRTUAL TABLE b USING fts5(body, content='', contentless_delete=1)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 30; i++ {
		if _, err := tx.ExecArgs("INSERT INTO b(rowid, body) VALUES(?,?)", int64(i),
			fmt.Sprintf("alpha doc%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db.Close()
	// The C library deletes two documents.
	runSQLite(t, path, "DELETE FROM b WHERE rowid IN (4,5);\n")
	want := "28"
	if got := strings.TrimSpace(runSQLite(t, path, "SELECT count(*) FROM b WHERE b MATCH 'alpha';\n")); got != want {
		t.Fatalf("C found %q rows after its own delete, want %s", got, want)
	}
	// This engine reads the same state, including the C library's tombstone.
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if got := trimRows(queryText(t, db2, "SELECT count(*) FROM b WHERE b MATCH 'alpha'")); got != want {
		t.Fatalf("we found %q rows after the C library's delete, want %s", got, want)
	}
	if got := trimRows(queryText(t, db2, "SELECT group_concat(id) FROM b_docsize")); strings.Contains(got, ",4,") || strings.HasPrefix(got, "4,") {
		t.Fatalf("docsize still holds a deleted document: %q", got)
	}
	if got := trimRows(queryText(t, db2, "PRAGMA integrity_check")); got != "ok" {
		t.Fatalf("integrity_check = %q", got)
	}
}

// TestFTSContentlessWriteToCFile writes to a contentless table the C library created,
// which has no content table: the insert tokenises the statement's values and writes a
// segment, so nothing but the index and the size rows is stored. The C library must read
// the result.
func TestFTSContentlessWriteToCFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cft.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE c USING fts5(body, content='');\n"+
		"INSERT INTO c(rowid, body) VALUES(1,'alpha beta');\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM c WHERE c MATCH 'alpha'")); got != "1" {
		t.Fatalf("reading a C contentless table: %q", got)
	}
	if _, err := db.Exec("INSERT INTO c(rowid, body) VALUES(2,'gamma alpha'),(3,'delta beta')"); err != nil {
		t.Fatalf("insert into a C contentless table: %v", err)
	}
	for _, c := range []struct{ sql, want string }{
		{"SELECT count(*) FROM c WHERE c MATCH 'alpha'", "2"},
		{"SELECT count(*) FROM c WHERE c MATCH 'beta'", "2"},
		{"SELECT count(*) FROM c WHERE c MATCH 'gamma'", "1"},
		{"SELECT count(*) FROM c", "3"},
		{"SELECT group_concat(id) FROM c_docsize", "1,2,3"},
		{"PRAGMA integrity_check", "ok"},
	} {
		if got := trimRows(queryText(t, db, c.sql)); got != c.want {
			t.Errorf("%s = %q, want %s", c.sql, got, c.want)
		}
	}
	// No content table was created by the write.
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM sqlite_master WHERE name = 'c_content'")); got != "0" {
		t.Errorf("the write created a content table")
	}
	db.Close()
	got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM c WHERE c MATCH 'alpha';\nSELECT count(*) FROM c;\n")
	if got != "ok\n2\n3\n" {
		t.Fatalf("C answered %q", got)
	}
}

// TestFTSContentlessDeleteOnCFile deletes and updates documents of a contentless_delete=1
// table the C library created. Those writes need no text: the postings are rewritten and
// the size row is dropped. A rebuild would have no source here, so it must never be the
// fallback.
func TestFTSContentlessDeleteOnCFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dcf.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE b USING fts5(body, content='', contentless_delete=1);\n"+
		"INSERT INTO b(rowid, body) VALUES(1,'alpha one'),(2,'beta alpha'),(3,'gamma alpha');\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM b WHERE b MATCH 'alpha'")); got != "3" {
		t.Fatalf("reading: %q", got)
	}
	if _, err := db.Exec("DELETE FROM b WHERE rowid = 2"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	// A contentless table keeps no text, so an UPDATE must give every column, as the C
	// library requires.
	if _, err := db.Exec("UPDATE b SET body = 'omega alpha' WHERE rowid = 3"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := db.Exec("DELETE FROM b WHERE body = 'alpha'"); err == nil {
		t.Fatalf("a delete by text on a contentless table was accepted")
	}
	for _, c := range []struct{ sql, want string }{
		{"SELECT count(*) FROM b WHERE b MATCH 'alpha'", "2"},
		{"SELECT count(*) FROM b WHERE b MATCH 'beta'", "0"},
		{"SELECT count(*) FROM b WHERE b MATCH 'gamma'", "0"},
		{"SELECT count(*) FROM b WHERE b MATCH 'omega'", "1"},
		{"SELECT count(*) FROM b", "2"},
		{"PRAGMA integrity_check", "ok"},
	} {
		if got := trimRows(queryText(t, db, c.sql)); got != c.want {
			t.Errorf("%s = %q, want %s", c.sql, got, c.want)
		}
	}
	db.Close()
	got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM b WHERE b MATCH 'alpha';\nSELECT group_concat(id) FROM b_docsize;\n")
	if got != "ok\n2\n1,3\n" {
		t.Fatalf("C answered %q", got)
	}
}

// TestFTSContentlessDeleteAfterCMarker deletes and updates rows after the C
// library has already written a delete marker. The postings rewrite must keep
// that marker instead of falling back to a rebuild, which a contentless table
// cannot do.
func TestFTSContentlessDeleteAfterCMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dcm.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE b USING fts5(body, content='', contentless_delete=1);\n"+
		"INSERT INTO b(rowid, body) VALUES(1,'alpha one'),(2,'beta alpha'),(3,'gamma alpha');\n"+
		"DELETE FROM b WHERE rowid=1;\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM b WHERE rowid=2"); err != nil {
		t.Fatalf("delete after C marker: %v", err)
	}
	if _, err := db.Exec("UPDATE b SET body='omega alpha' WHERE rowid=3"); err != nil {
		t.Fatalf("update after C marker: %v", err)
	}
	for _, c := range []struct{ sql, want string }{
		{"SELECT count(*) FROM b WHERE b MATCH 'alpha'", "1"},
		{"SELECT count(*) FROM b WHERE b MATCH 'beta'", "0"},
		{"SELECT count(*) FROM b WHERE b MATCH 'gamma'", "0"},
		{"SELECT count(*) FROM b WHERE b MATCH 'omega'", "1"},
		{"SELECT count(*) FROM b", "1"},
		{"PRAGMA integrity_check", "ok"},
	} {
		if got := trimRows(queryText(t, db, c.sql)); got != c.want {
			t.Errorf("%s = %q, want %q", c.sql, got, c.want)
		}
	}
	db.Close()
	got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM b WHERE b MATCH 'alpha';\nSELECT group_concat(id) FROM b_docsize;\n")
	if got != "ok\n1\n3\n" {
		t.Fatalf("C answered %q", got)
	}
}
