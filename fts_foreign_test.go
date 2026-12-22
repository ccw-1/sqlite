package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestFTSWriteToCFile writes to a full text table the C library created. A plain
// table keeps its text in %_content, so the index can be rebuilt (or a segment
// appended) whatever wrote it; the C library must then read the file back. Before
// this worked, every write to such a table was refused because the table has no
// marker row in %_config, which made a database written by the C library
// read-only here.
func TestFTSWriteToCFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cf.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE f USING fts5(a, b);\n"+
		"INSERT INTO f VALUES('one two','three'),('alpha beta','gamma');\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM f WHERE f MATCH 'beta'")); got != "1" {
		t.Fatalf("reading a C file: %q", got)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if _, err := tx.ExecArgs("INSERT INTO f VALUES(?,?)", fmt.Sprintf("delta%d", i), "epsilon zeta"); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "UPDATE f SET a = 'omega' WHERE rowid = 1")
	mustExecT(t, db, "DELETE FROM f WHERE rowid = 2")
	for _, c := range []struct{ sql, want string }{
		{"SELECT count(*) FROM f WHERE f MATCH 'epsilon'", "40"},
		{"SELECT count(*) FROM f WHERE f MATCH 'omega'", "1"},
		{"SELECT count(*) FROM f WHERE f MATCH 'alpha'", "0"},
		{"SELECT count(*) FROM f", "41"},
	} {
		if got := trimRows(queryText(t, db, c.sql)); got != c.want {
			t.Errorf("%s = %q, want %s", c.sql, got, c.want)
		}
	}
	// The commands a plain table accepts run too.
	for _, cmd := range []string{"optimize", "integrity-check", "rebuild"} {
		if _, err := db.Exec("INSERT INTO f(f) VALUES('" + cmd + "')"); err != nil {
			t.Errorf("%s: %v", cmd, err)
		}
	}
	db.Close()
	// The C library validates the file and agrees about the contents.
	got := runSQLite(t, path, strings.Join([]string{
		"PRAGMA integrity_check;",
		"SELECT count(*) FROM f WHERE f MATCH 'epsilon';",
		"SELECT count(*) FROM f WHERE f MATCH 'omega';",
		"SELECT a, b FROM f WHERE rowid = 3;",
	}, "\n")+"\n")
	if got != "ok\n40\n1\ndelta0|epsilon zeta\n" {
		t.Fatalf("C answered %q", got)
	}
}

// TestFTSForeignContentRefused keeps the guard where a rebuild would lose data: a
// contentless or external content table has no text to rebuild from.
func TestFTSForeignContentRefused(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ name, create string }{
		{"contentless", "CREATE VIRTUAL TABLE f USING fts5(a, content='');\nINSERT INTO f VALUES('alpha beta');\n"},
		{"external", "CREATE TABLE doc(id INTEGER PRIMARY KEY, body);\nINSERT INTO doc VALUES(1,'alpha beta');\n" +
			"CREATE VIRTUAL TABLE f USING fts5(body, content='doc', content_rowid='id');\n" +
			"INSERT INTO f(f) VALUES('rebuild');\n"},
	} {
		path := filepath.Join(dir, c.name+".db")
		runSQLite(t, path, c.create)
		db, err := Open(path)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := trimRows(queryText(t, db, "SELECT count(*) FROM f WHERE f MATCH 'alpha'")); got != "1" {
			t.Errorf("%s: reading found %q rows", c.name, got)
		}
		_, err = db.Exec("INSERT INTO f VALUES('gamma')")
		if c.name == "contentless" {
			// A contentless table is written by tokenising the statement, so an insert is
			// accepted; a delete or an update it does not allow is refused by ftsCheckDML.
			if err != nil {
				t.Errorf("contentless: insert refused: %v", err)
			}
			if _, err := db.Exec("DELETE FROM f"); err == nil {
				t.Errorf("contentless: a delete without contentless_delete was accepted")
			}
		} else if err == nil {
			t.Errorf("%s: a write to a foreign table was accepted", c.name)
		} else if !strings.Contains(err.Error(), c.name) {
			t.Errorf("%s: the error does not name the content mode: %v", c.name, err)
		}
		// Reading commands are still allowed, and a rebuild is refused.
		if _, err := db.Exec("INSERT INTO f(f) VALUES('integrity-check')"); err != nil {
			t.Errorf("%s: integrity-check refused: %v", c.name, err)
		}
		if _, err := db.Exec("INSERT INTO f(f) VALUES('rebuild')"); err == nil {
			t.Errorf("%s: rebuild on a foreign table was accepted", c.name)
		}
		db.Close()
	}
}

// TestDeleteMarkerRowidReuse requires the newest occurrence of a document id to
// decide: a delete marks an id in a new segment, and a later insert can reuse the
// id in another, so the marker must not outlive the reuse. Treating any marker as
// final dropped the re-inserted document, which made MATCH miss a row the C library
// finds.
func TestDeleteMarkerRowidReuse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reuse.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE ft USING fts5(body);\n"+
		"INSERT INTO ft(rowid, body) VALUES(1,'alpha one');\n"+
		"INSERT INTO ft(rowid, body) VALUES(2,'beta two');\n"+
		"DELETE FROM ft WHERE rowid = 1;\n"+
		"INSERT INTO ft(rowid, body) VALUES(1,'gamma alpha');\n"+
		"DELETE FROM ft WHERE rowid = 2;\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, c := range []struct{ sql, want string }{
		{"SELECT count(*) FROM ft WHERE ft MATCH 'alpha'", "1"},
		{"SELECT rowid, body FROM ft WHERE ft MATCH 'alpha'", "1|gamma alpha"},
		{"SELECT count(*) FROM ft WHERE ft MATCH 'beta'", "0"},
		{"SELECT count(*) FROM ft WHERE ft MATCH 'one'", "0"},
		{"SELECT count(*) FROM ft", "1"},
	} {
		if got := trimRows(queryText(t, db, c.sql)); got != c.want {
			t.Errorf("%s = %q, want %q", c.sql, got, c.want)
		}
	}
	// The C library answers the same.
	if got := runSQLite(t, path, "SELECT rowid, body FROM ft WHERE ft MATCH 'alpha';"); strings.TrimSpace(got) != "1|gamma alpha" {
		t.Fatalf("C answered %q", got)
	}
}
