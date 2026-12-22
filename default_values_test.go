package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestColumnDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "defaults.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT DEFAULT 'x', c INT DEFAULT 5, d INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t(a) VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t(a,b) VALUES (2,NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(3)); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c,d FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|x|5|") || !strings.Contains(out, "2||5|") || !strings.Contains(out, "3|x|5|") {
		t.Fatalf("defaults:\n%s", out)
	}
}

func TestExistingColumnDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "defaults2.db")
	runSQLite(t, path, `
CREATE TABLE t(a INT, b TEXT DEFAULT 'x', c INT DEFAULT 7);
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO t(a) VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|x|7") {
		t.Fatalf("existing defaults:\n%s", out)
	}
}

func TestDefaultValuesAndUpdateDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "defaults3.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT DEFAULT 'x', c INT DEFAULT 5)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t DEFAULT VALUES"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'y',9)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET b = DEFAULT, c = DEFAULT WHERE a = 1"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "|x|5") || !strings.Contains(out, "1|x|5") {
		t.Fatalf("default values/update:\n%s", out)
	}
}
