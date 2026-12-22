package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestExecReturning(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "er.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT)"); err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec("INSERT INTO t VALUES (1),(2) RETURNING a")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 2 {
		t.Fatalf("rows affected %d", res.RowsAffected)
	}
	if _, err := db.Exec("UPDATE t SET a=a+1 RETURNING a"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t WHERE a=2 RETURNING a"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "3" {
		t.Fatalf("rows %q", got)
	}
}
