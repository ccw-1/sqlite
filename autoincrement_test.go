package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAutoincrementWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auto.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := db.Exec("INSERT INTO t(b) VALUES ('x')"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("DELETE FROM t WHERE id = 3"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t(b) VALUES ('y')"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT id,b FROM t ORDER BY id; SELECT name,seq FROM sqlite_sequence;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "4|y") || !strings.Contains(out, "t|4") {
		t.Fatalf("autoincrement:\n%s", out)
	}
	if _, err := db.Exec("INSERT INTO t(id,b) VALUES (10,'z')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t(b) VALUES ('w')"); err != nil {
		t.Fatal(err)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT id,b FROM t ORDER BY id; SELECT name,seq FROM sqlite_sequence;")
	if !strings.Contains(out, "11|w") || !strings.Contains(out, "t|11") {
		t.Fatalf("explicit id:\n%s", out)
	}
}

func TestExistingAutoincrementTableWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auto2.db")
	runSQLite(t, path, `
CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, b TEXT);
INSERT INTO t(b) VALUES ('one'),('two');
DELETE FROM t WHERE id = 2;
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO t(b) VALUES ('three')"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT id,b FROM t ORDER BY id; SELECT name,seq FROM sqlite_sequence;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3|three") || !strings.Contains(out, "t|3") {
		t.Fatalf("existing autoincrement:\n%s", out)
	}
}
