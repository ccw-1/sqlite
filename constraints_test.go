package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestNotNullAndCheckConstraints(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cons.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT NOT NULL, c INT CHECK (c > 0), CHECK (b <> 'bad'))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'ok',1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (2,NULL,1)"); err == nil {
		t.Fatal("NULL accepted in NOT NULL column")
	}
	if _, err := db.Exec("INSERT INTO t VALUES (3,'ok',0)"); err == nil {
		t.Fatal("CHECK accepted c=0")
	}
	if _, err := db.Exec("INSERT INTO t VALUES (4,'bad',1)"); err == nil {
		t.Fatal("table CHECK accepted bad")
	}
	if _, err := db.Exec("UPDATE t SET b = NULL WHERE a = 1"); err == nil {
		t.Fatal("NULL accepted by UPDATE")
	}
	if _, err := db.Exec("UPDATE t SET c = -1 WHERE a = 1"); err == nil {
		t.Fatal("CHECK accepted by UPDATE")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|ok|1") {
		t.Fatalf("constraints:\n%s", out)
	}
}

func TestExistingNotNullAndCheckWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cons2.db")
	runSQLite(t, path, `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT NOT NULL, c INT CHECK (c >= 0));
INSERT INTO t VALUES (1,'one',1);
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO t VALUES (2,'two',2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (3,NULL,1)"); err == nil {
		t.Fatal("NULL accepted")
	}
	if _, err := db.Exec("UPDATE t SET c = -1 WHERE a = 1"); err == nil {
		t.Fatal("CHECK accepted")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2|two|2") {
		t.Fatalf("existing constraints:\n%s", out)
	}
}
