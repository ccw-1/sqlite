package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSQLTransactions(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "sqltx.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN; INSERT INTO t VALUES (1); INSERT INTO t VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("inside tx count %q", got)
	}
	if _, err := db.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "0" {
		t.Fatalf("after rollback count %q", got)
	}
	if _, err := db.Exec("BEGIN; INSERT INTO t VALUES (3); END"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "3" {
		t.Fatalf("after commit rows %q", got)
	}
	if _, err := db.Exec("BEGIN; CREATE TABLE u(b TEXT); INSERT INTO u VALUES ('x'); COMMIT"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT b FROM u")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "x" {
		t.Fatalf("new table %q", got)
	}
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN"); err == nil {
		t.Fatal("nested BEGIN accepted")
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("COMMIT"); err == nil {
		t.Fatal("COMMIT without tx accepted")
	}
}
