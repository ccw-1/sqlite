package sqlite

import (
	"path/filepath"
	"testing"
	"time"
)

// TestReaderRunsWhileWriterIsOpen is the read side of the WAL concurrency work: a reader takes a
// read mark instead of the file lock, so an open write transaction does not block it. It sees the
// committed state until the writer commits, and the next statement sees the new state.
func TestReaderRunsWhileWriterIsOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rw.db")
	writer, err := Create(path, Options{WAL: true, SharedWAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	noSync(t, writer)
	mustExecT(t, writer, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, writer, "INSERT INTO t VALUES(1,'a'),(2,'b'),(3,'c')")
	reader, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	tx, err := writer.Begin()
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		n   string
		err error
	}
	done := make(chan result, 1)
	go func() {
		done <- result{n: trimRows(queryText(t, reader, "SELECT count(*) FROM t")), err: nil}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.n != "3" {
			t.Fatalf("reader saw %q rows during the write, want 3", got.n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the reader blocked behind an open write transaction")
	}
	if _, err := tx.Exec("INSERT INTO t VALUES(4,'d')"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, reader, "SELECT count(*) FROM t")); got != "4" {
		t.Fatalf("reader saw %q rows after the commit, want 4", got)
	}
}

// TestWriterRunsWhileStreamIsOpen is the other direction: a stream's read mark does not exclude the
// WAL write lock, so a writer commits while the stream is open, and the stream keeps its snapshot.
func TestWriterRunsWhileStreamIsOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rw.db")
	writer, err := Create(path, Options{WAL: true, SharedWAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	noSync(t, writer)
	mustExecT(t, writer, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, writer, "INSERT INTO t VALUES(1,'a'),(2,'b'),(3,'c')")
	reader, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	rows, err := reader.QueryStream("SELECT a, b FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.stream == nil || rows.stream.shmMark == nil {
		t.Fatal("the stream took no read mark")
	}
	mustExecT(t, writer, "INSERT INTO t VALUES(4,'d')")
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("the open stream saw %d rows, want its snapshot of 3", n)
	}
	if got := trimRows(queryText(t, reader, "SELECT count(*) FROM t")); got != "4" {
		t.Fatalf("a new statement saw %q rows, want 4", got)
	}
}
