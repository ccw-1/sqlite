package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestChangesFunctions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ours.db")
	ref := filepath.Join(dir, "ref.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	execBoth := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("ours %s: %v", q, err)
		}
		if out := runSQLite(t, ref, q+";"); strings.Contains(strings.ToLower(out), "error") {
			t.Fatalf("ref %s: %s", q, out)
		}
	}
	execBoth("CREATE TABLE t(a INT)")
	check := func(want string) {
		t.Helper()
		rows, err := db.Query("SELECT changes(), total_changes(), last_insert_rowid()")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	check("0|0|0")
	execBoth("INSERT INTO t VALUES (1),(2)")
	check("2|2|2")
	execBoth("UPDATE t SET a=a+1")
	check("2|4|2")
	if _, err := db.Query("SELECT a FROM t"); err != nil {
		t.Fatal(err)
	}
	check("2|4|2")
}
