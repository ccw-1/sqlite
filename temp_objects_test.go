package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTempObjects(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "to.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TEMP TABLE t(a INT, b TEXT); CREATE TEMP VIEW v AS SELECT a FROM t; CREATE INDEX i ON t(b); CREATE TEMP TABLE log(x INT); CREATE TEMP TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log VALUES(new.a); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'x'),(2,'y')"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT * FROM v ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1\n2" {
		t.Fatalf("view %q", got)
	}
	rows, err = db.Query("SELECT x FROM log ORDER BY x")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1\n2" {
		t.Fatalf("trigger %q", got)
	}
	rows, err = db.Query("PRAGMA database_list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rowsText(collect(t, rows)), "1|temp|") {
		t.Fatal("database_list missing temp")
	}
}

func TestTempDropObjects(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "td.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TEMP TABLE t(a INT, b TEXT); CREATE TEMP VIEW v AS SELECT a FROM t; CREATE INDEX i ON t(b); CREATE TEMP TABLE log(x INT); CREATE TEMP TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log VALUES(new.a); END; INSERT INTO t VALUES (1,'x')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP TRIGGER tr"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (2,'y')"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT x FROM log")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1" {
		t.Fatalf("trigger still fired: %q", got)
	}
	if _, err := db.Exec("DROP INDEX i"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP VIEW v"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("SELECT * FROM v"); err == nil {
		t.Fatal("temp view still queryable")
	}
}
