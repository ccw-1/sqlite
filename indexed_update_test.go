package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

// Review finding P1: an UPDATE that changed an indexed column marked the whole index
// dirty and rebuilt it at commit, which is linear in the table size per statement. It
// now moves the one entry, falling back to a rebuild only when an index changes many
// rows in one transaction or when the entry is a separator or its leaf would empty.
func TestIndexedColumnUpdateMovesEntry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "iu.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ins, err := tx.Prepare("INSERT INTO t VALUES(NULL,?,?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2000; i++ {
		if _, err := ins.Exec("value"+strconv.Itoa(i), i); err != nil {
			t.Fatal(err)
		}
	}
	ins.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE INDEX tb ON t(b)")
	// Every row's index entry must agree with its row after a handful of updates.
	before := indexRebuildCount.Load()
	for i := 0; i < 10; i++ {
		if _, err := db.ExecArgs("UPDATE t SET b=? WHERE a=?", "moved"+strconv.Itoa(i), int64(i*7+1)); err != nil {
			t.Fatal(err)
		}
	}
	if got := indexRebuildCount.Load() - before; got != 0 {
		t.Errorf("a single-row indexed update rebuilt an index %d times", got)
	}
	// The index still answers correctly, and integrity holds.
	if got := trimRows(queryText(t, db, "SELECT a FROM t WHERE b = 'moved3'")); got != "22" {
		t.Errorf("index lookup found %q, want 22", got)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity: %s", got)
	}
	// A bulk update of one index in one transaction may rebuild it once, and the
	// index must still agree with the rows.
	if _, err := db.Exec("UPDATE t SET b = 'bulk'"); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t WHERE b = 'bulk'")); got != "2000" {
		t.Errorf("bulk update left %q rows, want 2000", got)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity after a bulk update: %s", got)
	}
	// A partial index only receives the rows that match it.
	mustExecT(t, db, "CREATE INDEX tpartial ON t(c) WHERE c > 1000")
	if _, err := db.Exec("UPDATE t SET c = 5000 WHERE a IN (1,2,3)"); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t WHERE c = 5000")); got != "3" {
		t.Errorf("partial index query found %q rows, want 3", got)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity with a partial index: %s", got)
	}
}
