package sqlite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A stream in WAL mode runs on a private read-only handle, so it holds a snapshot
// instead of the read lock: a writer on the same connection proceeds, the stream
// keeps seeing the rows it started with, and a later stream sees the new rows.
func TestQueryStreamSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{
		"PRAGMA journal_mode=wal",
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)",
		"BEGIN",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 50; i++ {
		if _, err := db.ExecArgs("INSERT INTO t(b) VALUES(?)", "seed"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryStream("SELECT a, b FROM t")
	if err != nil {
		t.Fatal(err)
	}
	// A write on the same connection must not wait for the stream.
	done := make(chan error, 1)
	go func() {
		_, err := db.ExecArgs("INSERT INTO t VALUES(?,?)", 999, "late")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("write beside the stream: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the writer waited for the stream")
	}
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if n != 50 {
		t.Fatalf("stream saw %d rows, want the 50 of its snapshot", n)
	}
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "51" {
		t.Fatalf("table count = %q, want 51", got)
	}
	fresh, err := db.QueryStream("SELECT a, b FROM t")
	if err != nil {
		t.Fatal(err)
	}
	n = 0
	for fresh.Next() {
		n++
	}
	fresh.Close()
	if n != 51 {
		t.Fatalf("a new stream saw %d rows, want 51", n)
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" {
		t.Fatalf("integrity: %s", got)
	}
}

// A stream that has not been read yet keeps its snapshot across a commit and a
// truncating checkpoint.
func TestQueryStreamSnapshotSurvivesCheckpoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "PRAGMA journal_mode=wal")
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b INT)")
	mustExecT(t, db, "BEGIN")
	for i := 0; i < 20; i++ {
		mustExecT(t, db, "INSERT INTO t(b) VALUES(1)")
	}
	mustExecT(t, db, "COMMIT")
	rows, err := db.QueryStream("SELECT a, b FROM t")
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "BEGIN")
	for i := 0; i < 500; i++ {
		mustExecT(t, db, "INSERT INTO t(b) VALUES(2)")
	}
	mustExecT(t, db, "COMMIT")
	// The checkpoint has to wait for the snapshot: its first column is the busy
	// flag.
	if got := queryText(t, db, "PRAGMA wal_checkpoint(TRUNCATE)"); !strings.HasPrefix(got, "1|") {
		t.Fatalf("checkpoint beside a snapshot = %q, want busy", got)
	}
	n := 0
	for rows.Next() {
		n++
	}
	rows.Close()
	if n != 20 {
		t.Fatalf("the unread stream saw %d rows, want 20", n)
	}
	// Once the stream is closed the checkpoint can run.
	if got := queryText(t, db, "PRAGMA wal_checkpoint(TRUNCATE)"); !strings.HasPrefix(got, "0|") {
		t.Fatalf("checkpoint after the stream = %q, want it to succeed", got)
	}
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "520" {
		t.Fatalf("count = %q", got)
	}
	// VACUUM rewrites the file, so it refuses while a snapshot is live.
	rows2, err := db.QueryStream("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Vacuum(); err == nil {
		t.Fatal("VACUUM should refuse while a snapshot is live")
	}
	rows2.Close()
}

// Without a write-ahead log, and inside a write transaction, a stream keeps the
// read lock it always had.
func TestQueryStreamSnapshotFallbacks(t *testing.T) {
	dir := t.TempDir()
	rollback := filepath.Join(dir, "r.db")
	db, err := Create(rollback, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY)")
	mustExecT(t, db, "INSERT INTO t VALUES(1),(2),(3)")
	rows, err := db.QueryStream("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	rows.Close()
	if n != 3 {
		t.Fatalf("rollback stream saw %d rows", n)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO t VALUES(4)"); err != nil {
		t.Fatal(err)
	}
	rows, err = tx.Query("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	n = 0
	for rows.Next() {
		n++
	}
	rows.Close()
	if n != 4 {
		t.Fatalf("transaction stream saw %d rows, want 4", n)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db.Close()
	// A private database has no path, so it uses the locked path too.
	mem, err := Create(filepath.Join(dir, "m.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	mustExecT(t, mem, "CREATE TABLE t(a INTEGER PRIMARY KEY); INSERT INTO t VALUES(7)")
	rows, err = mem.QueryStream("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() || rows.Values()[0].Int != 7 {
		t.Fatalf("stream rows: %v", rows.Values())
	}
	rows.Close()
}

// A checkpoint keeps the file in write-ahead log mode with an empty log, which is
// what the C library does.
func TestWALCheckpointKeepsWALMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "k.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "PRAGMA journal_mode=wal")
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY)")
	mustExecT(t, db, "BEGIN")
	for i := 0; i < 40; i++ {
		mustExecT(t, db, "INSERT INTO t DEFAULT VALUES")
	}
	mustExecT(t, db, "COMMIT")
	if got := queryText(t, db, "PRAGMA wal_checkpoint(TRUNCATE)"); got == "" {
		t.Fatal("no checkpoint result")
	}
	if got := queryText(t, db, "PRAGMA journal_mode"); got != "wal" {
		t.Fatalf("journal_mode after a truncating checkpoint = %q", got)
	}
	if got := queryText(t, db, "PRAGMA wal_checkpoint(TRUNCATE)"); got != "0|0|0" {
		t.Fatalf("second checkpoint = %q, want 0|0|0", got)
	}
	st, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatalf("the log should stay, empty: %v", err)
	}
	if st.Size() != 0 {
		t.Fatalf("the log holds %d bytes after a truncating checkpoint", st.Size())
	}
	mustExecT(t, db, "INSERT INTO t DEFAULT VALUES")
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "41" {
		t.Fatalf("count after the checkpoint = %q", got)
	}
	// The C library reads the file after the checkpoint and the later write.
	if out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;"); out != "ok\n41\n" {
		t.Fatalf("C after checkpoint:\n%s", out)
	}
	// Leaving WAL mode removes the log.
	if got := queryText(t, db, "PRAGMA journal_mode=delete"); got != "delete" {
		t.Fatalf("journal_mode=delete returned %q", got)
	}
	if _, err := os.Stat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("the log should be gone after leaving WAL mode: %v", err)
	}
}
