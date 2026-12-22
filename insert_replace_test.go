package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestInsertOrReplace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replace.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT UNIQUE, c INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'one',1),(2,'two',2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT OR REPLACE INTO t VALUES (1,'ONE',10)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT OR REPLACE INTO t VALUES (3,'two',30)"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|ONE|10") || !strings.Contains(out, "3|two|30") || strings.Contains(out, "2|two") {
		t.Fatalf("insert or replace:\n%s", out)
	}
}

func TestInsertOrReplaceWithoutRowid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replace2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a TEXT, b INT, PRIMARY KEY(a)) WITHOUT ROWID"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('x',1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT OR REPLACE INTO t VALUES ('x',2)"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "x|2") || strings.Contains(out, "x|1") {
		t.Fatalf("wr insert or replace:\n%s", out)
	}
}
