package sqlite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJournalModeSwitching(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jm.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	r, err := db.Query("PRAGMA journal_mode=wal")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Next() || r.Values()[0].Text(EncUTF8) != "wal" {
		t.Fatalf("set wal: %v", r.Values())
	}
	r.Close()
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatalf("WAL missing: %v", err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	r, err = db.Query("PRAGMA journal_mode")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Next() || r.Values()[0].Text(EncUTF8) != "wal" {
		t.Fatalf("get wal: %v", r.Values())
	}
	r.Close()
	r, err = db.Query("PRAGMA journal_mode=delete")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Next() || r.Values()[0].Text(EncUTF8) != "delete" {
		t.Fatalf("set delete: %v", r.Values())
	}
	r.Close()
	if !walLogIsEmpty(t, path) {
		t.Fatal("the log still holds frames after leaving WAL mode")
	}
	if _, err := db.Exec("INSERT INTO t VALUES (3)"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; PRAGMA journal_mode; SELECT a FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "delete") || !strings.Contains(out, "3") {
		t.Fatalf("journal mode:\n%s", out)
	}
	if _, err := db.Exec("PRAGMA journal_mode=sideways"); err == nil {
		t.Fatal("invalid journal mode accepted")
	}
}
