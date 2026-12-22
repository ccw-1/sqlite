package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestExecUpdateDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "u.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL); INSERT INTO t VALUES (1,'a',1.5),(2,'b',2.5),(3,'c',3.5),(4,'d',4.5);"); err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec("UPDATE t SET b = 'X', c = 9.5 WHERE a <= 2")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 2 {
		t.Fatalf("updated %d", res.RowsAffected)
	}
	res, err = db.Exec("UPDATE t SET a = 100 WHERE a = 1")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 1 {
		t.Fatalf("rekey updated %d", res.RowsAffected)
	}
	res, err = db.Exec("DELETE FROM t WHERE a > 3 AND a < 100")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 1 {
		t.Fatalf("deleted %d", res.RowsAffected)
	}
	rows, err := db.Query("SELECT a,b,c FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	got := collect(t, rows)
	if len(got) != 3 || got[0][0].Int != 2 || got[2][0].Int != 100 {
		t.Fatalf("rows: %#v", got)
	}
	if got[0][1].Text(EncUTF8) != "X" || got[0][2].Float != 9.5 {
		t.Fatalf("values: %#v", got[0])
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2|X|9.5") || !strings.Contains(out, "100|X|9.5") {
		t.Fatalf("sqlite:\n%s", out)
	}
}

func TestTxExecUpdateDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ut.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO t VALUES (1,'a'),(2,'b'); UPDATE t SET b='z' WHERE a=2;"); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query("SELECT b FROM t WHERE a=2")
	if err != nil {
		t.Fatal(err)
	}
	got := collect(t, rows)
	if len(got) != 1 || got[0][0].Text(EncUTF8) != "z" {
		t.Fatalf("inside tx: %#v", got)
	}
	if _, err := tx.Exec("DELETE FROM t WHERE a=1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	got = collect(t, rows)
	if len(got) != 1 || got[0][0].Int != 1 {
		t.Fatalf("after commit: %#v", got)
	}
}
