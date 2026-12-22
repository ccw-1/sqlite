package sqlite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWALIncrementalCheckpoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wi.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA journal_mode=wal; CREATE TABLE t(a INT, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 80; i++ {
		if _, err := tx.ExecArgs("INSERT INTO t VALUES (?, ?)", i, strings.Repeat("x", 50)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	steps := 0
	for {
		remaining, err := db.CheckpointPages(1)
		if err != nil {
			t.Fatal(err)
		}
		steps++
		if steps > 1000 {
			t.Fatal("checkpoint did not finish")
		}
		if remaining == 0 {
			break
		}
		if _, err := os.Stat(path + "-wal"); err != nil {
			t.Fatalf("WAL removed before checkpoint finished: %v", err)
		}
	}
	if !walLogIsEmpty(t, path) {
		t.Fatal("WAL still holds frames after a checkpoint")
	}
	rows, err := db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "80" {
		t.Fatalf("rows: %q", got)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "80") {
		t.Fatalf("C SQLite: %s", out)
	}
}
