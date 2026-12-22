package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDeferredForeignKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dfk.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
PRAGMA foreign_keys = ON;
CREATE TABLE p(id INTEGER PRIMARY KEY);
CREATE TABLE c(pid INT REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED);
`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO c VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO p VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO c VALUES (2)"); err == nil {
		t.Fatal("deferred child without parent committed")
	}
	if _, err := db.Exec("INSERT INTO p VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM c;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1") {
		t.Fatalf("deferred fk:\n%s", out)
	}
}

func TestDeferredParentDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dfk2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
PRAGMA foreign_keys = ON;
CREATE TABLE p(id INTEGER PRIMARY KEY);
CREATE TABLE c(pid INT REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED);
INSERT INTO p VALUES (1);
INSERT INTO c VALUES (1);
`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("DELETE FROM p WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO p VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE c SET pid = 2"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT pid FROM c;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2") {
		t.Fatalf("deferred parent delete:\n%s", out)
	}
}
