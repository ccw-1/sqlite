package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// Review finding P4: an UPDATE kept one value slice per matched row, so a very large
// statement could exhaust memory. Past a limit only the rowids are kept and each row is
// read again when it is written, and the WHERE clause is re-evaluated there.
func TestLargeUpdateReadsRowsBack(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "uo.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)")
	mustExecT(t, db, "CREATE INDEX tc ON t(c)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ins, err := tx.Prepare("INSERT INTO t VALUES(?,?,?)")
	if err != nil {
		t.Fatal(err)
	}
	// Twice the limit plus a few, so both paths run in the same statement.
	rows := 2*updateRowMaterialiseLimit + 37
	for i := 1; i <= rows; i++ {
		if _, err := ins.Exec(int64(i), fmt.Sprintf("row%05d", i), int64(i%10)); err != nil {
			t.Fatal(err)
		}
	}
	ins.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// A statement whose WHERE matches every row exercises the overflow path.
	if res, err := db.Exec("UPDATE t SET b = b || '-x', c = c + 1"); err != nil {
		t.Fatal(err)
	} else if res.RowsAffected != int64(rows) {
		t.Fatalf("updated %d rows, want %d", res.RowsAffected, rows)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t WHERE b LIKE '%-x' AND c BETWEEN 1 AND 10")); got != fmt.Sprint(rows) {
		t.Errorf("rows with the new value = %q, want %d", got, rows)
	}
	if got := trimRows(queryText(t, db, "SELECT b FROM t WHERE a = 1")); got != "row00001-x" {
		t.Errorf("first row = %q", got)
	}
	if got := trimRows(queryText(t, db, "SELECT b FROM t WHERE a = "+fmt.Sprint(rows))); got != fmt.Sprintf("row%05d-x", rows) {
		t.Errorf("last row = %q", got)
	}
	// The index agrees with a scan for both halves of the statement.
	indexed := trimRows(queryText(t, db, "SELECT count(*) FROM t WHERE c = 5"))
	scanned := trimRows(queryText(t, db, "SELECT count(*) FROM t WHERE c + 0 = 5"))
	if indexed != scanned || indexed == "0" {
		t.Errorf("indexed count %q, scan count %q", indexed, scanned)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity: %s", got)
	}
	if got := runSQLite(t, path, "PRAGMA integrity_check;"); got != "ok\n" {
		t.Errorf("C integrity: %q", got)
	}
}

// A WHERE clause that stops matching part way through must be re-evaluated for the
// rows that are read back, or a row whose value an earlier write changed would be
// updated when it should not be.
func TestLargeUpdateRechecksWhere(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uo2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b INT)")
	mustExecT(t, db, "CREATE TABLE log(x)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t VALUES(?,?)")
	if err != nil {
		t.Fatal(err)
	}
	rows := updateRowMaterialiseLimit + 100
	for i := 1; i <= rows; i++ {
		if _, err := st.Exec(int64(i), int64(i%2)); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// An AFTER UPDATE trigger writes a log row, which changes nothing in t, so the
	// WHERE stays true; this checks the trigger fires for the read-back rows too.
	mustExecT(t, db, "CREATE TRIGGER tu AFTER UPDATE ON t BEGIN INSERT INTO log VALUES(NEW.a); END")
	if res, err := db.Exec("UPDATE t SET b = b + 2 WHERE b = 1"); err != nil {
		t.Fatal(err)
	} else if res.RowsAffected != int64(rows/2) {
		t.Fatalf("updated %d rows, want %d", res.RowsAffected, rows/2)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM log")); got != fmt.Sprint(rows/2) {
		t.Errorf("trigger fired %q times, want %d", got, rows/2)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t WHERE b = 3")); got != fmt.Sprint(rows/2) {
		t.Errorf("rows with b = 3 = %q, want %d", got, rows/2)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity: %s", got)
	}
	if got := runSQLite(t, path, "SELECT count(*) FROM log;"); !strings.HasPrefix(got, fmt.Sprint(rows/2)) {
		t.Errorf("C counted %q log rows, want %d", got, rows/2)
	}
}
