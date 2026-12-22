package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateOrIgnoreReplace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upor.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT UNIQUE, c INT); INSERT INTO t VALUES (1,'one',1),(2,'two',2),(3,'three',3)"); err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec("UPDATE OR IGNORE t SET b='one' WHERE a=2")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 0 {
		t.Fatalf("ignore affected %d", res.RowsAffected)
	}
	res, err = db.Exec("UPDATE OR REPLACE t SET b='one' WHERE a=2")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 1 {
		t.Fatalf("replace affected %d", res.RowsAffected)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || strings.Contains(out, "1|one|") || !strings.Contains(out, "2|one|2") {
		t.Fatalf("update or:\n%s", out)
	}
	res, err = db.Exec("UPDATE OR REPLACE t SET a=3 WHERE a=2")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 1 {
		t.Fatalf("rowid replace affected %d", res.RowsAffected)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3|one|2") || strings.Contains(out, "3|three|3") {
		t.Fatalf("rowid replace:\n%s", out)
	}
}

func TestUpdateOrWithoutRowid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upor2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a TEXT, b INT, PRIMARY KEY(a)) WITHOUT ROWID; INSERT INTO t VALUES ('x',1),('y',2)"); err != nil {
		t.Fatal(err)
	}
	if res, err := db.Exec("UPDATE OR IGNORE t SET a='x' WHERE a='y'"); err != nil || res.RowsAffected != 0 {
		t.Fatalf("ignore: %v %+v", err, res)
	}
	if res, err := db.Exec("UPDATE OR REPLACE t SET a='x' WHERE a='y'"); err != nil || res.RowsAffected != 1 {
		t.Fatalf("replace: %v %+v", err, res)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "x|2") || strings.Contains(out, "y|") {
		t.Fatalf("wr update or:\n%s", out)
	}
}
