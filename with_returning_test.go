package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWithDMLReturning(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "wret.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (5)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("WITH c(x) AS (VALUES (1),(2)) INSERT INTO t SELECT x FROM c RETURNING a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1\n2" {
		t.Fatalf("insert returning %q", got)
	}
	rows, err = db.Query("WITH c(x) AS (VALUES (1)) UPDATE t SET a=a+10 WHERE a IN (SELECT x FROM c) RETURNING a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "11" {
		t.Fatalf("update returning %q", got)
	}
	rows, err = db.Query("WITH c(x) AS (VALUES (2)) DELETE FROM t WHERE a IN (SELECT x FROM c) RETURNING a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("delete returning %q", got)
	}
}
