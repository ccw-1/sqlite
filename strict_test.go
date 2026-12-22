package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestStrictTableWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "strict.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(a INT, b TEXT NOT NULL, c REAL, d BLOB, e ANY) STRICT`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'one',2.5,NULL,'any')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('bad','two',1,NULL,1)"); err == nil {
		t.Fatal("text accepted in INT column")
	}
	if _, err := db.Exec("INSERT INTO t VALUES (2,NULL,1,NULL,1)"); err == nil {
		t.Fatal("NULL accepted in NOT NULL column")
	}
	// TEXT affinity converts the integer, so the STRICT check accepts it.
	if _, err := db.Exec("UPDATE t SET b = 3 WHERE a = 1"); err != nil {
		t.Fatalf("integer into a TEXT column: %v", err)
	}
	if _, err := db.Exec("UPDATE t SET c = 7 WHERE a = 1"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c,d,e FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|3|7.0|") {
		t.Fatalf("strict table:\n%s", out)
	}
}

func TestExistingStrictTableWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "strict2.db")
	runSQLite(t, path, `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT NOT NULL, c INT, d REAL) STRICT;
INSERT INTO t VALUES (1,'one',2,3.5);
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO t VALUES (2,'two',3,4.5)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET c = 'x' WHERE a = 1"); err == nil {
		t.Fatal("text accepted in INT column")
	}
	if _, err := db.Exec("UPDATE t SET b = 'ONE' WHERE a = 1"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|ONE|2") || !strings.Contains(out, "2|two|3") {
		t.Fatalf("existing strict table:\n%s", out)
	}
}

func TestStrictWithoutRowid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "swr.db")
	runSQLite(t, path, `
CREATE TABLE t(a TEXT, b INT, c REAL, PRIMARY KEY(a,b)) WITHOUT ROWID, STRICT;
INSERT INTO t VALUES ('x',1,1.5);
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO t VALUES ('y',2,2.5)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('z','bad',1.0)"); err == nil {
		t.Fatal("text accepted in STRICT INT column")
	}
	if _, err := db.Exec("UPDATE t SET c = 'bad' WHERE a = 'x'"); err == nil {
		t.Fatal("text accepted in STRICT REAL column")
	}
	if _, err := db.Exec("UPDATE t SET c = 1.25 WHERE a = 'x'"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "x|1|1.25") || !strings.Contains(out, "y|2|2.5") {
		t.Fatalf("strict without rowid:\n%s", out)
	}
}
