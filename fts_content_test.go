package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestFTSCExternalContent(t *testing.T) {
	if !oracleHasModule(t, "fts5") {
		t.Skip("oracle has no fts5 module")
	}
	setup := `CREATE TABLE t(id INTEGER PRIMARY KEY, a, b);
INSERT INTO t VALUES(1,'alpha','one'),(2,'beta','two');
CREATE VIRTUAL TABLE ft USING fts5(a, b, content='t', content_rowid='id');
INSERT INTO ft(ft) VALUES('rebuild');
`
	queries := []string{
		"SELECT 'match-alpha', rowid FROM ft WHERE ft MATCH 'alpha'",
		"SELECT 'match-beta', rowid FROM ft WHERE ft MATCH 'beta'",
		"SELECT 'scan', rowid, a, b FROM ft ORDER BY rowid",
		"SELECT 'content', a, b FROM t ORDER BY id",
		"SELECT 'hl', highlight(ft, 0, '[', ']') FROM ft WHERE ft MATCH 'alpha'",
		"SELECT 'sn', snippet(ft, 0, '[', ']', '..', 3) FROM ft WHERE ft MATCH 'alpha'",
		"SELECT 'bm', printf('%.6f', bm25(ft)) FROM ft WHERE ft MATCH 'alpha'",
	}
	run := func(t *testing.T, db *DB, oraPath string) {
		t.Helper()
		for _, q := range queries {
			want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
			rows, err := db.Query(q)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
				t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
			}
		}
	}
	ourPath := filepath.Join(t.TempDir(), "ours.db")
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	oraPath := filepath.Join(t.TempDir(), "oracle.db")
	runSQLite(t, oraPath, setup)
	run(t, db, oraPath)

	// An index-only insert is searchable but has no content row to scan.
	step := "INSERT INTO ft(rowid, a, b) VALUES(3,'gamma','three');\n"
	if _, err := db.Exec(step); err != nil {
		t.Fatal(err)
	}
	runSQLite(t, oraPath, step)
	for _, q := range []string{
		"SELECT 'match-gamma', count(*) FROM ft WHERE ft MATCH 'gamma'",
	} {
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}

	// DELETE removes the index entry, not the content row.
	del := "DELETE FROM ft WHERE rowid=2;\n"
	if _, err := db.Exec(del); err != nil {
		t.Fatal(err)
	}
	runSQLite(t, oraPath, del)
	for _, q := range []string{
		"SELECT 'after-delete', count(*) FROM ft WHERE ft MATCH 'beta'",
		"SELECT 'content-kept', count(*) FROM t",
		"SELECT 'delete-all' FROM ft LIMIT 0",
	} {
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	// The command form used inside content table triggers.
	trig := "INSERT INTO ft(ft, rowid, a, b) VALUES('delete', 1, 'alpha', 'one');\n"
	if _, err := db.Exec(trig); err != nil {
		t.Fatal(err)
	}
	runSQLite(t, oraPath, trig)
	for _, q := range []string{
		"SELECT 'after-trigger-delete', count(*) FROM ft WHERE ft MATCH 'alpha'",
		"SELECT 'after-trigger-content', count(*) FROM t",
	} {
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}

	if _, err := db.Exec("INSERT INTO ft(ft) VALUES('delete-all')"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT count(*) FROM ft WHERE ft MATCH 'alpha'")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "0" {
		t.Fatalf("delete-all left %q", got)
	}
}

func TestFTSContentless(t *testing.T) {
	if !oracleHasModule(t, "fts5") {
		t.Skip("oracle has no fts5 module")
	}
	setup := `CREATE VIRTUAL TABLE ft USING fts5(a, b, content='');
INSERT INTO ft(rowid, a, b) VALUES(1,'alpha','one'),(2,'beta','two');
INSERT INTO ft(a, b) VALUES('gamma','three');
`
	queries := []string{
		"SELECT 'scan', rowid, quote(a), quote(b) FROM ft ORDER BY rowid",
		"SELECT 'match', rowid FROM ft WHERE ft MATCH 'alpha' ORDER BY rowid",
		"SELECT 'count', count(*) FROM ft",
		"SELECT 'bm', printf('%.3f', bm25(ft)) FROM ft WHERE ft MATCH 'alpha'",
		"SELECT 'hl', quote(highlight(ft, 0, '[', ']')) FROM ft WHERE ft MATCH 'alpha'",
		"SELECT 'sn', quote(snippet(ft, 0, '[', ']', '..', 3)) FROM ft WHERE ft MATCH 'alpha'",
		"SELECT 'rank-order', rowid FROM ft WHERE ft MATCH 'alpha OR beta OR gamma' ORDER BY rank, rowid",
	}
	ourPath := filepath.Join(t.TempDir(), "ours.db")
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	oraPath := filepath.Join(t.TempDir(), "oracle.db")
	runSQLite(t, oraPath, setup)
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	for _, sql := range []string{
		"DELETE FROM ft WHERE rowid=1",
		"UPDATE ft SET a='x' WHERE rowid=2",
		"INSERT INTO ft(ft) VALUES('rebuild')",
	} {
		if _, err := db.Exec(sql); err == nil {
			t.Errorf("%s should fail on a contentless table", sql)
		}
	}
}

func TestFTSCExternalContentErrors(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "e.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmts := []string{
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a, k)",
		"INSERT INTO t VALUES(1,'alpha',10)",
	}
	for _, sql := range stmts {
		if _, err := db.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	// content_rowid may name any column, as the C library allows: reading takes the document
	// id from it, and writing is what this engine still refuses, because a rebuild takes the
	// id from the content row it scans.
	if _, err := db.Exec("CREATE VIRTUAL TABLE bad USING fts5(a, content='t', content_rowid='k')"); err != nil {
		t.Fatalf("create should defer the check: %v", err)
	}
	if _, err := db.Exec("INSERT INTO bad(bad) VALUES('rebuild')"); err == nil {
		t.Fatal("a rebuild with content_rowid naming a non-rowid column should fail")
	}
	// Reading does not fail: this engine's own table has no documents, because the rebuild
	// that would fill it is the step refused above. A table the C library created is read
	// from the declared content table, and TestFTSContentRowidColumn covers that.
	if _, err := db.Query("SELECT rowid, a FROM bad"); err != nil {
		t.Fatalf("reading the table: %v", err)
	}
	// A content table without one of the columns cannot be rebuilt.
	if _, err := db.Exec("CREATE VIRTUAL TABLE missing USING fts5(a, b, content='t')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO missing(missing) VALUES('rebuild')"); err == nil {
		t.Fatal("rebuild should fail when a column is missing")
	}
	// A content table that does not exist fails on use.
	if _, err := db.Exec("CREATE VIRTUAL TABLE gone USING fts5(a, content='nosuch')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO gone(gone) VALUES('rebuild')"); err == nil {
		t.Fatal("rebuild with a missing content table should fail")
	}
}
