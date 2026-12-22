package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPageBackup(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	src, err := Create(srcPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1),(2),(3)"); err != nil {
		t.Fatal(err)
	}
	dstPath := filepath.Join(dir, "dst.db")
	b, err := src.NewPageBackup(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if b.Remaining() == 0 {
		t.Fatal("backup has no pages")
	}
	done, err := b.Step(1)
	if err != nil || done {
		t.Fatalf("first step: done=%v err=%v", done, err)
	}
	done, err = b.Step(-1)
	if err != nil || !done {
		t.Fatalf("final step: done=%v err=%v", done, err)
	}
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	dst, err := Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := dst.Query("SELECT a FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1\n2\n3" {
		t.Fatalf("backup rows: %q", got)
	}
	dst.Close()
	out := runSQLite(t, dstPath, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3") {
		t.Fatalf("C SQLite backup: %s", out)
	}

	dst2 := filepath.Join(dir, "dst2.db")
	b, err = src.NewPageBackup(dst2)
	if err != nil {
		t.Fatal(err)
	}
	if done, err := b.Step(-1); err != nil || !done {
		t.Fatalf("one-shot step: done=%v err=%v", done, err)
	}
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
}
