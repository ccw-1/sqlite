package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupTo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "src.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); INSERT INTO t VALUES (1,'x'),(2,'y')"); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "backup.db")
	if err := db.BackupTo(dst); err != nil {
		t.Fatal(err)
	}
	b, err := Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := b.Query("SELECT a,b FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1|x\n2|y" {
		t.Fatalf("backup rows: %q", got)
	}
	if _, err := b.Exec("INSERT INTO t VALUES (3,'z')"); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.BackupTo(dst); err != nil {
		t.Fatal(err)
	}
	b, err = Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	rows, err = b.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("overwritten backup count: %q", got)
	}
	b.Close()
}
