package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestReverseUnorderedSelects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rev.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1),(2),(3)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA reverse_unordered_selects=ON"); err != nil {
		t.Fatal(err)
	}
	check := func(q, want string) {
		t.Helper()
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Fatalf("%s: got %q want %q", q, got, want)
		}
	}
	check("SELECT a FROM t", "3\n2\n1")
	check("SELECT a FROM t ORDER BY a", "1\n2\n3")
	check("SELECT a, count(*) FROM t GROUP BY a", "3|1\n2|1\n1|1")
	check("SELECT DISTINCT a FROM t", "3\n2\n1")
	check("SELECT a FROM t LIMIT 2", "3\n2")
	check("SELECT a FROM t LIMIT 2 OFFSET 1", "2\n1")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "3\n2\n1" {
		t.Fatalf("tx reverse: %q", got)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA reverse_unordered_selects=OFF"); err != nil {
		t.Fatal(err)
	}
	check("SELECT a FROM t", "1\n2\n3")
}
