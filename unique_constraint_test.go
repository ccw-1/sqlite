package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUniqueConstraintWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uniq.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT UNIQUE, c INT, UNIQUE(c))"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'one',1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (2,'one',2)"); err == nil {
		t.Fatal("duplicate column UNIQUE accepted")
	}
	if _, err := db.Exec("INSERT INTO t VALUES (3,'three',1)"); err == nil {
		t.Fatal("duplicate table UNIQUE accepted")
	}
	if _, err := db.Exec("INSERT INTO t VALUES (4,NULL,4),(5,NULL,5)"); err != nil {
		t.Fatalf("NULL values in UNIQUE: %v", err)
	}
	if _, err := db.Exec("UPDATE t SET b = 'one' WHERE a = 4"); err == nil {
		t.Fatal("duplicate accepted by UPDATE")
	}
	if _, err := db.Exec("UPDATE t SET c = 9 WHERE a = 1"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a; PRAGMA index_list(t);")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|one|9") || !strings.Contains(out, "sqlite_autoindex_t_1") || !strings.Contains(out, "sqlite_autoindex_t_2") {
		t.Fatalf("unique constraints:\n%s", out)
	}
}

func TestExistingUniqueConstraintWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uniq2.db")
	runSQLite(t, path, `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT UNIQUE, c INT);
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
	if _, err := db.Exec("INSERT INTO t VALUES (3,'one',3)"); err == nil {
		t.Fatal("duplicate accepted")
	}
	if _, err := db.Exec("UPDATE t SET b = 'TWO' WHERE a = 2"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2|TWO") {
		t.Fatalf("existing unique:\n%s", out)
	}
}

func TestCompositeUniqueConstraint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uniq3.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT, c TEXT, UNIQUE(a,b))"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,1,'x'),(1,2,'y'),(2,1,'z')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,1,'dup')"); err == nil {
		t.Fatal("composite duplicate accepted")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3") {
		t.Fatalf("composite unique:\n%s", out)
	}
}
