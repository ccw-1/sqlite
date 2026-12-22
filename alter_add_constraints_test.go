package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAlterAddColumnConstraints(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "aac.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA foreign_keys=ON; CREATE TABLE p(id INTEGER PRIMARY KEY); INSERT INTO p VALUES (1); CREATE TABLE t(a INT); INSERT INTO t VALUES (5)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN c INT CHECK(c>0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN p INT REFERENCES p(id)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN s TEXT COLLATE NOCASE"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t(a,c,p,s) VALUES (1,-1,1,'X')"); err == nil {
		t.Fatal("new CHECK not enforced")
	}
	if _, err := db.Exec("INSERT INTO t(a,c,p,s) VALUES (1,2,9,'X')"); err == nil {
		t.Fatal("new FK not enforced")
	}
	if _, err := db.Exec("INSERT INTO t(a,c,p,s) VALUES (1,2,1,'X')"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a FROM t WHERE s='x'")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1" {
		t.Fatalf("column collation %q", got)
	}
}
