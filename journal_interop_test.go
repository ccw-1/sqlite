package sqlite

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestJournalRollbackByC writes the rollback journal this engine would write at
// commit, leaves it beside the database without applying the pages, and checks
// that the C library rolls the copy back to the pre-transaction state.
func TestJournalRollbackByC(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "j.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t SELECT value, 'row-'||value FROM generate_series(1,50)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("DELETE FROM t WHERE a <= 10"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO t SELECT value+100, 'new' FROM generate_series(1,40)"); err != nil {
		t.Fatal(err)
	}
	// Build the journal exactly as commit does, but do not write the pages.
	w := tx.w
	records := make([]journalRecord, 0, len(w.original))
	for pgno, p := range w.original {
		records = append(records, journalRecord{pgno: pgno, page: p})
	}
	if len(records) == 0 {
		t.Fatal("the transaction touched no page")
	}
	if err := writeJournal(path, db.pageSize, int64(db.hdr.PageCount), records, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-journal"); err != nil {
		t.Fatalf("no journal written: %v", err)
	}
	// Copy the database and the journal as a crash would leave them, then roll
	// this connection back so the copy stays untouched.
	cpDir := filepath.Join(dir, "crash")
	if err := os.Mkdir(cpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cp := filepath.Join(cpDir, "j.db")
	copyFileTo(t, path, cp)
	copyFileTo(t, path+"-journal", cp+"-journal")
	tx.Rollback()
	out := strings.TrimSpace(runSQLite(t, cp, "SELECT count(*), sum(a) FROM t; PRAGMA integrity_check;"))
	lines := strings.Split(out, "\n")
	if len(lines) != 2 || lines[0] != "50|1275" || lines[1] != "ok" {
		t.Fatalf("C did not roll the journal back: %q", out)
	}
}

// TestRollbackModeExcludesCOracle checks that a write transaction here blocks a
// C writer in rollback journal mode too.
func TestRollbackModeExcludesCOracle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "r.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES(1,'one')"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO t VALUES(2,'two')"); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sqliteCLI(t), "-batch", path)
	cmd.Stdin = strings.NewReader("INSERT INTO t VALUES(3,'three');\n")
	out, _ := cmd.CombinedOutput()
	if !strings.Contains(string(out), "database is locked") {
		t.Fatalf("C wrote beside our transaction: %q", out)
	}
}

// TestReadOnlyFile checks that a file without write permission opens for reads
// and refuses writes with ErrReadOnly.
func TestReadOnlyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ro.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES(1)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(path, 0o644)
	ro, err := Open(path)
	if err != nil {
		t.Fatalf("open a read-only file: %v", err)
	}
	defer ro.Close()
	if got := queryText(t, ro, "SELECT count(*) FROM t"); got != "1" {
		t.Fatalf("read: %q", got)
	}
	if _, err := ro.Exec("INSERT INTO t VALUES(2)"); err == nil {
		t.Fatal("write on a read-only file was accepted")
	} else if !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("unexpected write error: %v", err)
	}
}

// TestStaleJournalIgnored checks that a non-hot journal left by a C connection
// in persist mode is not rolled back: the rows stay and a write works.
func TestStaleJournalIgnored(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.db")
	runSQLite(t, path, "PRAGMA journal_mode=persist;\nCREATE TABLE t(a INTEGER PRIMARY KEY);\nINSERT INTO t VALUES(1),(2),(3);\n")
	if _, err := os.Stat(path + "-journal"); err != nil {
		t.Skipf("the C shell left no persist journal: %v", err)
	}
	_ = prepareDBFile(path)
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open with a stale journal: %v", err)
	}
	defer db.Close()
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "3" {
		t.Fatalf("rows after a stale journal: %q", got)
	}
	if _, err := db.Exec("INSERT INTO t VALUES(4)"); err != nil {
		t.Fatalf("write after a stale journal: %v", err)
	}
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "4" {
		t.Fatalf("rows after the write: %q", got)
	}
}
