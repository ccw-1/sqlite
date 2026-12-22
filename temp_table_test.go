package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTempTables(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "temp.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TEMP TABLE t(a INT, b TEXT); CREATE TEMP TABLE u(x INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (10,'a'),(20,'b'); INSERT INTO u VALUES (7)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a,b FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "10|a\n20|b" {
		t.Fatalf("temp rows %q", got)
	}
	if _, err := db.Exec("UPDATE t SET b='c' WHERE a=10; DELETE FROM t WHERE a=20"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT a,b FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "10|c" {
		t.Fatalf("after dml %q", got)
	}
	if _, err := db.Exec("DROP TABLE t"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1" {
		t.Fatalf("main after temp drop %q", got)
	}
}
