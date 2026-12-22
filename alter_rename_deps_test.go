package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRenameColumnDependents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rdeps.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(a INT, b INT);
		CREATE VIEW v AS SELECT a FROM t;
		CREATE TABLE log(x INT);
		CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log VALUES (new.a); END;
		INSERT INTO t VALUES (1,2);`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t RENAME COLUMN a TO c"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t(c,b) VALUES (3,4)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT c FROM v ORDER BY c")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1\n3" {
		t.Fatalf("view %q", got)
	}
	rows, err = db.Query("SELECT x FROM log ORDER BY x")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1\n3" {
		t.Fatalf("log %q", got)
	}
}
