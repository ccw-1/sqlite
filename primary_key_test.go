package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTextPrimaryKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pk.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a TEXT PRIMARY KEY, b INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('x',1),('y',2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('x',3)"); err == nil {
		t.Fatal("duplicate text primary key accepted")
	}
	if _, err := db.Exec("INSERT INTO t VALUES (NULL,4),(NULL,5)"); err != nil {
		t.Fatalf("NULL text keys: %v", err)
	}
	if _, err := db.Exec("UPDATE t SET a = 'x' WHERE a = 'y'"); err == nil {
		t.Fatal("duplicate accepted by UPDATE")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t; PRAGMA index_list(t);")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "4") || !strings.Contains(out, "sqlite_autoindex_t_1") {
		t.Fatalf("text primary key:\n%s", out)
	}
}

func TestExistingTextPrimaryKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pk2.db")
	runSQLite(t, path, `
CREATE TABLE t(a TEXT PRIMARY KEY, b INT);
INSERT INTO t VALUES ('x',1);
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO t VALUES ('y',2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('x',3)"); err == nil {
		t.Fatal("duplicate accepted")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "y|2") {
		t.Fatalf("existing text primary key:\n%s", out)
	}
}

func TestCompositePrimaryKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pk3.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a TEXT, b INT, c TEXT, PRIMARY KEY(a,b))"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('x',1,'one'),('x',2,'two')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('x',1,'dup')"); err == nil {
		t.Fatal("composite primary key duplicate accepted")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2") {
		t.Fatalf("composite primary key:\n%s", out)
	}
}
