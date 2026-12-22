package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestFTSInsertOrReplace requires INSERT OR REPLACE on a full text table to replace
// the document: the old postings and size row go, the new text is indexed, and the
// C library validates the result. The conflict clause is also what made the
// statement fall through to the virtual table insert, which has no rowid column.
func TestFTSInsertOrReplace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rep.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE VIRTUAL TABLE ft USING fts5(title, body)")
	mustExecT(t, db, "INSERT INTO ft(rowid, title, body) VALUES(1,'one','alpha beta'),(2,'two','gamma delta')")
	mustExecT(t, db, "INSERT OR REPLACE INTO ft(rowid, title, body) VALUES(1,'uno','epsilon zeta')")
	for _, c := range []struct{ sql, want string }{
		{"SELECT rowid, title, body FROM ft ORDER BY rowid", "1|uno|epsilon zeta\n2|two|gamma delta"},
		{"SELECT count(*) FROM ft WHERE ft MATCH 'epsilon'", "1"},
		{"SELECT count(*) FROM ft WHERE ft MATCH 'zeta'", "1"},
		{"SELECT count(*) FROM ft WHERE ft MATCH 'alpha'", "0"},
		{"SELECT count(*) FROM ft WHERE ft MATCH 'one'", "0"},
		{"SELECT count(*) FROM ft", "2"},
	} {
		if got := trimRows(queryText(t, db, c.sql)); got != c.want {
			t.Errorf("%s = %q, want %q", c.sql, got, c.want)
		}
	}
	// OR IGNORE leaves an existing document alone.
	mustExecT(t, db, "INSERT OR IGNORE INTO ft(rowid, title, body) VALUES(2,'dos','theta')")
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'theta'")); got != "0" {
		t.Errorf("OR IGNORE replaced the document")
	}
	// A delete and a re-insert of the same id in one transaction is a replace too,
	// and its postings and averages have to agree afterwards.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("DELETE FROM ft WHERE rowid = 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO ft(rowid, title, body) VALUES(2,'deux','iota kappa')"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'iota'")); got != "1" {
		t.Errorf("re-inserted document: %q", got)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'gamma'")); got != "0" {
		t.Errorf("the deleted document still matches")
	}
	db.Close()
	// The C library agrees about the contents and validates the inverted index,
	// which also checks the averages record against the documents.
	got := runSQLite(t, path, strings.Join([]string{
		"PRAGMA integrity_check;",
		"SELECT rowid, title, body FROM ft ORDER BY rowid;",
		"SELECT count(*) FROM ft WHERE ft MATCH 'epsilon';",
		"SELECT count(*) FROM ft WHERE ft MATCH 'gamma';",
	}, "\n")+"\n")
	want := "ok\n1|uno|epsilon zeta\n2|deux|iota kappa\n1\n0\n"
	if got != want {
		t.Fatalf("C answered %q, want %q", got, want)
	}
}

// TestFTSReplaceKeepsAveragesCounter requires the document counter and the token
// totals in the averages record to describe the documents that exist. A replace
// used to leave them one document too high, which the C library reports as a
// malformed inverted index although every posting was right.
func TestFTSReplaceKeepsAveragesCounter(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "avg.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE VIRTUAL TABLE ft USING fts5(a)")
	for i := 0; i < 12; i++ {
		mustExecT(t, db, fmt.Sprintf("INSERT INTO ft(rowid, a) VALUES(%d,'word%d one')", i+1, i))
	}
	rowsReplaced := 0
	for i := 0; i < 12; i += 2 {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(fmt.Sprintf("INSERT OR REPLACE INTO ft(rowid, a) VALUES(%d,'other%d two')", i+1, i)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		rowsReplaced++
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft")); got != "12" {
		t.Fatalf("row count = %q", got)
	}
	// "two" is in every replaced document, "one" only in the untouched ones.
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'two'")); got != fmt.Sprint(rowsReplaced) {
		t.Fatalf("replaced rows = %q, want %d", got, rowsReplaced)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'one'")); got != fmt.Sprint(12-rowsReplaced) {
		t.Fatalf("untouched rows = %q, want %d", got, 12-rowsReplaced)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Fatalf("integrity_check = %q", got)
	}
}

// TestFTSInsertOrReplaceFailsWithoutReplaceClause requires a plain INSERT that
// reuses an existing document id to fail, as the content table's primary key
// requires.
func TestFTSInsertOrReplaceFailsWithoutReplaceClause(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "dup.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE VIRTUAL TABLE ft USING fts5(a)")
	mustExecT(t, db, "INSERT INTO ft(rowid, a) VALUES(1,'alpha')")
	if _, err := db.Exec("INSERT INTO ft(rowid, a) VALUES(1,'beta')"); err == nil {
		t.Fatalf("a duplicate document id was accepted")
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'alpha'")); got != "1" {
		t.Fatalf("the failed insert changed the index: %q", got)
	}
}
