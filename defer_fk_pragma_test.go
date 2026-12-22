package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDeferForeignKeysPragma(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "dfk.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA foreign_keys=ON; CREATE TABLE p(id INTEGER PRIMARY KEY); CREATE TABLE c(pid INT REFERENCES p(id))"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO c VALUES (1)"); err == nil {
		t.Fatal("immediate child insert accepted")
	}
	if _, err := db.Exec("PRAGMA defer_foreign_keys=ON"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN; INSERT INTO c VALUES (1); INSERT INTO p VALUES (1); COMMIT"); err != nil {
		t.Fatal(err)
	}
	if rows, err := db.Query("PRAGMA defer_foreign_keys"); err != nil {
		t.Fatal(err)
	} else if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "0" {
		t.Fatalf("defer flag after commit %q", got)
	}
	if _, err := db.Exec("BEGIN; PRAGMA defer_foreign_keys=ON; INSERT INTO c VALUES (2); COMMIT"); err == nil {
		t.Fatal("deferred child without parent committed")
	} else {
		db.Exec("ROLLBACK")
	}
	if _, err := db.Exec("BEGIN; PRAGMA defer_foreign_keys=ON; INSERT INTO c VALUES (2); INSERT INTO p VALUES (2); COMMIT"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN; PRAGMA defer_foreign_keys=ON; DELETE FROM p WHERE id=2; COMMIT"); err == nil {
		t.Fatal("deferred parent delete committed")
	} else {
		db.Exec("ROLLBACK")
	}
	if _, err := db.Exec("BEGIN; PRAGMA defer_foreign_keys=ON; DELETE FROM p WHERE id=2; DELETE FROM c WHERE pid=2; COMMIT"); err != nil {
		t.Fatal(err)
	}
}
