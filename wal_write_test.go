package sqlite

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWALCreateWriteRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.db")
	db, err := Create(path, Options{PageSize: 1024, WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'one'),(2,'two');"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatalf("WAL file missing: %v", err)
	}
	if _, err := os.Stat(path + "-journal"); !os.IsNotExist(err) {
		t.Fatalf("rollback journal created in WAL mode: %v", err)
	}
	rows, err := db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	got := collect(t, rows)
	if len(got) != 1 || got[0][0].Int != 2 {
		t.Fatalf("read after WAL commit: %#v", got)
	}
	if _, err := db.Insert("t", Int(3), Text("three")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	removeSHM(path)
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*),group_concat(b,',') FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3|one,two,three") {
		t.Fatalf("sqlite WAL read:\n%s", out)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err = db.Query("SELECT b FROM t WHERE a = 3")
	if err != nil {
		t.Fatal(err)
	}
	got = collect(t, rows)
	if len(got) != 1 || got[0][0].Text(EncUTF8) != "three" {
		t.Fatalf("reopen WAL: %#v", got)
	}
}

func TestWALRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wr.db")
	db, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES (1,'one');"); err != nil {
		t.Fatal(err)
	}
	walBefore, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Insert("t", Int(2), Text("two")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	walAfter, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if walAfter.Size() != walBefore.Size() {
		t.Fatalf("rollback changed WAL size %d -> %d", walBefore.Size(), walAfter.Size())
	}
	if _, err := db.Insert("t", Int(3), Text("three")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	removeSHM(path)
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*),group_concat(b,',') FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2|one,three") {
		t.Fatalf("sqlite after rollback:\n%s", out)
	}
}

func removeSHM(path string) {
	os.Remove(path + "-shm")
}

func TestWriteExistingSQLiteWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sqwal.db")
	script := `
import sqlite3, os, sys
c = sqlite3.connect(sys.argv[1])
c.execute("PRAGMA journal_mode=wal")
c.execute("PRAGMA wal_autocheckpoint=0")
c.execute("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
c.execute("INSERT INTO t VALUES (1,'one'),(2,'two')")
c.commit()
os._exit(0)
`
	cmd := exec.Command("python3", "-c", script, path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("python: %v\n%s", err, out)
	}
	_ = prepareDBFile(path)
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatalf("SQLite did not leave a WAL: %v", err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(3), Text("three")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	removeSHM(path)
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*),group_concat(b,',') FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3|one,two,three") {
		t.Fatalf("sqlite after appending to its WAL:\n%s", out)
	}
}

func TestWALCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cp.db")
	db, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES (1,'one'),(2,'two');"); err != nil {
		t.Fatal(err)
	}
	if err := db.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if !walLogIsEmpty(t, path) {
		t.Fatal("WAL still holds frames after a checkpoint")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2") {
		t.Fatalf("after checkpoint:\n%s", out)
	}
	if _, err := db.Insert("t", Int(3), Text("three")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatalf("WAL not recreated: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestWALAutoCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auto.db")
	db, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetWALAutoCheckpoint(2)
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);"); err != nil {
		t.Fatal(err)
	}
	// Each insert is one transaction and at least one page frame. Two frames
	// trigger the automatic checkpoint.
	for i := 1; i <= 3; i++ {
		if _, err := db.Insert("t", Int(int64(i)), Text("v")); err != nil {
			t.Fatal(err)
		}
	}
	if !walLogIsEmpty(t, path) {
		t.Fatal("WAL was not checkpointed")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3") {
		t.Fatalf("after auto checkpoint:\n%s", out)
	}
}

func TestWALCheckpointTrimsFreeTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cptrim.db")
	db, err := Create(path, Options{WAL: true, PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); CREATE INDEX ib ON t(b);"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2000; i++ {
		if err := tx.InsertRowid("t", int64(i+1), Null(), Text(strings.Repeat("x", 40)+string(rune('a'+i%26)))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	before := pragmaCount(t, db, "PRAGMA page_count")
	if _, err := db.Exec("DELETE FROM t"); err != nil {
		t.Fatal(err)
	}
	if err := db.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	after := pragmaCount(t, db, "PRAGMA page_count")
	if after >= before {
		t.Fatalf("checkpoint did not shrink page_count: %d -> %d", before, after)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "0") {
		t.Fatalf("after checkpoint:\n%s", out)
	}
}

func TestWALCheckpointPragma(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cpp.db")
	db, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES (1,'one'),(2,'two');"); err != nil {
		t.Fatal(err)
	}
	r, err := db.Query("PRAGMA wal_checkpoint(PASSIVE)")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Next() {
		t.Fatal("wal_checkpoint returned no row")
	}
	v := r.Values()
	r.Close()
	if v[0].Int != 0 || v[1].Int <= 0 || v[2].Int != v[1].Int {
		t.Fatalf("wal_checkpoint = %v", v)
	}
	if !walLogIsEmpty(t, path) {
		t.Fatal("the log still holds frames after the checkpoint")
	}
	if _, err := db.Exec("INSERT INTO t VALUES (3,'three')"); err != nil {
		t.Fatal(err)
	}
	r, err = db.Query("PRAGMA wal_checkpoint(TRUNCATE)")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Next() || r.Values()[0].Int != 0 {
		t.Fatalf("truncate checkpoint: %v", r.Values())
	}
	r.Close()
	if _, err := db.Query("PRAGMA wal_checkpoint(sideways)"); err == nil {
		t.Fatal("invalid wal_checkpoint mode accepted")
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint"); err != nil {
		t.Fatal(err)
	}
}

func TestWALCheckpointPragmaWithoutWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nowal.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r, err := db.Query("PRAGMA wal_checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if !r.Next() {
		t.Fatal("no row")
	}
	v := r.Values()
	if v[0].Int != 0 || v[1].Int != -1 || v[2].Int != -1 {
		t.Fatalf("non-WAL wal_checkpoint = %v", v)
	}
}

// walLogIsEmpty reports whether the write-ahead log holds no frames. A checkpoint
// copies the log into the main file and leaves a zero length -wal, which is what
// the C library does, so the file itself stays.
func walLogIsEmpty(t *testing.T, path string) bool {
	t.Helper()
	st, err := os.Stat(path + "-wal")
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		t.Fatalf("stat WAL: %v", err)
	}
	return st.Size() == 0
}
