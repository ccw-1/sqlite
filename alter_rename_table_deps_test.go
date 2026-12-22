package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRenameTableDependents(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "rtdeps.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA foreign_keys=ON;
		CREATE TABLE p(id INTEGER PRIMARY KEY, v TEXT);
		CREATE TABLE c(pid INT REFERENCES p(id));
		CREATE VIEW pv AS SELECT id, v FROM p;
		CREATE TABLE log(x TEXT);
		CREATE TRIGGER ptr AFTER INSERT ON p BEGIN INSERT INTO log VALUES (new.v); END;
		INSERT INTO p VALUES (1,'a');`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE p RENAME TO q"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO q VALUES (2,'b')"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT id, v FROM pv ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1|a\n2|b" {
		t.Fatalf("view %q", got)
	}
	rows, err = db.Query("SELECT x FROM log ORDER BY x")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "a\nb" {
		t.Fatalf("log %q", got)
	}
	if _, err := db.Exec("INSERT INTO c VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO c VALUES (9)"); err == nil {
		t.Fatal("child FK was not rewritten")
	}
}
