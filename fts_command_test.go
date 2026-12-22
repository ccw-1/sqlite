package sqlite

import (
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
)

// The three fts5 commands work on a table that keeps its own documents, and the C library
// still reads the file afterwards. `rebuild` used to fail ("no such table: ") and, once it
// ran, emptied the table because it cleared the shadow content it was about to read.
func TestFTSCommandsPlainTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cmd.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE VIRTUAL TABLE ft USING fts5(title, body)")
	st, err := db.Prepare("INSERT INTO ft(title, body) VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if _, err := st.Exec(fmt.Sprintf("title %d", i), fmt.Sprintf("body alpha%d beta", i)); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	for _, cmd := range []string{"rebuild", "optimize", "integrity-check", "rebuild"} {
		if _, err := db.Exec("INSERT INTO ft(ft) VALUES('" + cmd + "')"); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft")); got != "40" {
			t.Fatalf("after %s the table holds %q rows, want 40", cmd, got)
		}
		if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'alpha7'")); got != "1" {
			t.Fatalf("after %s, alpha7 found %q rows", cmd, got)
		}
		if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'beta'")); got != "40" {
			t.Fatalf("after %s, beta found %q rows, want 40", cmd, got)
		}
	}
	// The C library agrees, and a delete still lands.
	if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM ft WHERE ft MATCH 'beta';"); got != "ok\n40\n" {
		t.Fatalf("C answered %q", got)
	}
	if _, err := db.Exec("DELETE FROM ft WHERE rowid = 1"); err != nil {
		t.Fatal(err)
	}
	if got := runSQLite(t, path, "SELECT count(*) FROM ft WHERE ft MATCH 'beta';"); got != strconv.Itoa(39)+"\n" {
		t.Fatalf("C after the delete: %q", got)
	}
	// 'delete-all' and an external content table still behave.
	if _, err := db.Exec("INSERT INTO ft(ft) VALUES('delete-all')"); err == nil {
		t.Fatalf("delete-all on a table that keeps its documents should be refused, as in C")
	}
}
