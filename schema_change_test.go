package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// A prepared statement has to survive, or fail cleanly, when the schema changes underneath
// it: the C library re-prepares and reports an error, and never returns stale results.
func TestSchemaChangeUnderStatement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sch.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "CREATE INDEX tb ON t(b)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'one'),(2,'two')")

	sel, err := db.Prepare("SELECT a, b FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	ins, err := db.Prepare("INSERT INTO t VALUES(?,?)")
	if err != nil {
		t.Fatal(err)
	}
	upd, err := db.Prepare("UPDATE t SET b = ? WHERE a = ?")
	if err != nil {
		t.Fatal(err)
	}
	byB, err := db.Prepare("SELECT a FROM t WHERE b = ?")
	if err != nil {
		t.Fatal(err)
	}

	// A statement that already ran keeps working while nothing changes.
	if got := stmtText(t, sel); got != "1|one\n2|two" {
		t.Fatalf("before the change: %q", got)
	}

	// A new column: the old positional INSERT no longer matches, as in C.
	mustExecT(t, db, "ALTER TABLE t ADD COLUMN c INT DEFAULT 7")
	if _, err := ins.Exec(int64(3), "three"); err == nil {
		t.Fatalf("the old positional INSERT succeeded after ADD COLUMN")
	} else if !strings.Contains(err.Error(), "values for") {
		t.Fatalf("ADD COLUMN gave %v", err)
	}
	// The SELECT still answers, now with the new column visible to SELECT *.
	if got := stmtText(t, sel); got != "1|one\n2|two" {
		t.Fatalf("after ADD COLUMN: %q", got)
	}
	if got := trimRows(queryText(t, db, "SELECT c FROM t WHERE a = 1")); got != "7" {
		t.Fatalf("the default of the new column is %q", got)
	}

	// Dropping the index the prepared statement was planned with must not break it.
	mustExecT(t, db, "DROP INDEX tb")
	if got := stmtTextArgs(t, byB, "two"); got != "2" {
		t.Fatalf("after DROP INDEX: %q", got)
	}
	// Dropping the table makes the prepared statements fail, not panic or return stale rows.
	mustExecT(t, db, "DROP TABLE t")
	if _, err := sel.Query(); err == nil {
		t.Fatalf("SELECT succeeded after DROP TABLE")
	} else if !strings.Contains(err.Error(), "no such table") {
		t.Fatalf("SELECT after DROP TABLE gave %v", err)
	}
	if _, err := upd.Exec("x", int64(1)); err == nil {
		t.Fatalf("UPDATE succeeded after DROP TABLE")
	}
	if _, err := ins.Exec(int64(4), "four"); err == nil {
		t.Fatalf("INSERT succeeded after DROP TABLE")
	}
	// Re-creating the table lets the same prepared statements work again.
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	if _, err := ins.Exec(int64(5), "five"); err != nil {
		t.Fatalf("INSERT after re-creating the table: %v", err)
	}
	if got := stmtText(t, sel); got != "5|five" {
		t.Fatalf("after re-creating the table: %q", got)
	}
	// The C library sees the same database.
	if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT a, b FROM t;"); got != "ok\n5|five\n" {
		t.Fatalf("C answered %q", got)
	}
}

// stmtText runs a prepared statement and renders its rows the way the C library prints them.
func stmtText(t *testing.T, st *Stmt) string {
	t.Helper()
	return stmtTextArgs(t, st)
}

func stmtTextArgs(t *testing.T, st *Stmt, args ...any) string {
	t.Helper()
	rows, err := st.Query(args...)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	out := rowsTextSQLite(collect(t, rows))
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return strings.TrimRight(out, "\n")
}
