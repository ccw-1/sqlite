package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func queryText(t *testing.T, db *DB, q string) string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return strings.TrimSpace(rowsText(collect(t, rows)))
}

func TestSQLSavepoints(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "savepoint.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN; INSERT INTO t VALUES (1,'a'); SAVEPOINT s; INSERT INTO t VALUES (2,'b'); ROLLBACK TO s; INSERT INTO t VALUES (3,'c'); RELEASE s; COMMIT"); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT id, v FROM t ORDER BY id"); got != "1|a\n3|c" {
		t.Fatalf("after savepoint rollback: %q", got)
	}

	// Releasing the outermost savepoint commits the transaction it opened, so a
	// later COMMIT reports no transaction, as SQLite reports it.
	if _, err := db.Exec("SAVEPOINT auto; INSERT INTO t VALUES (4,'d'); ROLLBACK TO auto; RELEASE auto"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("COMMIT"); err == nil {
		t.Fatal("COMMIT after releasing the outermost savepoint was accepted")
	}
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "2" {
		t.Fatalf("auto savepoint: %q", got)
	}

	if _, err := db.Exec("BEGIN; UPDATE t SET v='x' WHERE id=1; SAVEPOINT a; UPDATE t SET v='y' WHERE id=1; SAVEPOINT b; DELETE FROM t; ROLLBACK TO a; RELEASE a; COMMIT"); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT v FROM t WHERE id=1"); got != "x" {
		t.Fatalf("nested savepoint: %q", got)
	}

	if _, err := db.Exec("BEGIN; SAVEPOINT d; CREATE TABLE tmp(x INT); INSERT INTO tmp VALUES (1); ROLLBACK TO SAVEPOINT d; RELEASE SAVEPOINT d; COMMIT"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("SELECT * FROM tmp"); err == nil {
		t.Fatal("table created in rolled-back savepoint survived")
	}

	if _, err := db.Exec("BEGIN; SAVEPOINT c; ROLLBACK TO missing"); err == nil {
		t.Fatal("missing savepoint accepted")
	}
	db.Exec("ROLLBACK")
	if _, err := db.Exec("RELEASE missing"); err == nil {
		t.Fatal("release without savepoint accepted")
	}
}
