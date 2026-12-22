package sqlite

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func copyFileTo(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
}

// TestWALInteropWithSOracle checks that a write-ahead log written here is
// readable by the C library after a simulated crash, and that a log left by a
// killed C writer is readable here.
func TestWALInteropWithCOracle(t *testing.T) {
	dir := t.TempDir()
	// Our writer commits into the log and keeps the database open, so the copy
	// is what another process would find after a crash.
	path := filepath.Join(dir, "ours.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=wal"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if _, err := db.Exec(fmt.Sprintf("INSERT INTO t VALUES(%d,'v%d')", i+1, i)); err != nil {
			t.Fatal(err)
		}
	}
	if st, err := os.Stat(path + "-wal"); err != nil || st.Size() == 0 {
		t.Fatalf("no log after our writes: %v", err)
	}
	cpDir := filepath.Join(dir, "copy")
	if err := os.Mkdir(cpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cp := filepath.Join(cpDir, "ours.db")
	copyFileTo(t, path, cp)
	copyFileTo(t, path+"-wal", cp+"-wal")
	db.Close()
	out := strings.TrimSpace(runSQLite(t, cp, "SELECT count(*) FROM t;\nPRAGMA integrity_check;"))
	if !strings.HasPrefix(out, "50\n") || !strings.HasSuffix(out, "ok") {
		t.Fatalf("C on our log: %q", out)
	}

	// A C writer killed with its log unflushed leaves a log to recover here.
	cPath := filepath.Join(dir, "theirs.db")
	marker := filepath.Join(dir, "inserted")
	cmd := exec.Command(sqliteCLI(t), "-batch", cPath)
	// The marker is created only after the INSERT statement committed, so the
	// kill cannot land before the rows are in the log.
	cmd.Stdin = strings.NewReader("PRAGMA journal_mode=wal;\nPRAGMA wal_autocheckpoint=0;\nCREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);\nINSERT INTO t SELECT value, 'r'||value FROM generate_series(1,40);\n.system touch " + marker + "\n.system sleep 5\n")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if st, err := os.Stat(cPath + "-wal"); err != nil || st.Size() == 0 {
		t.Fatalf("C left no log: %v", err)
	}
	_ = prepareDBFile(cPath)
	ours, err := Open(cPath)
	if err != nil {
		t.Fatalf("open the C log: %v", err)
	}
	defer ours.Close()
	if got := queryText(t, ours, "SELECT count(*) FROM t"); got != "40" {
		t.Fatalf("rows recovered from the C log: %q", got)
	}
}

// TestWALExcludesOtherSQLiteWriters checks that a write transaction here blocks
// another SQLite build from writing the same database, because both take file
// locks even though only this engine keeps its own log index.
func TestWALExcludesOtherSQLiteWriters(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "w.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA journal_mode=wal"); err != nil {
		t.Fatal(err)
	}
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
