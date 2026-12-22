package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCountChanges(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "cc.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); PRAGMA count_changes=ON"); err != nil {
		t.Fatal(err)
	}
	check := func(q, want string) {
		t.Helper()
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Fatalf("%s: got %q want %q", q, got, want)
		}
	}
	check("INSERT INTO t VALUES (1),(2)", "2")
	check("UPDATE t SET a=3", "2")
	check("DELETE FROM t WHERE a=3", "2")
	if _, err := db.Exec("PRAGMA count_changes=OFF"); err != nil {
		t.Fatal(err)
	}
	// A DML statement through Query runs and returns no rows, like SQLite.
	rows, err := db.Query("INSERT INTO t VALUES (4)")
	if err != nil {
		t.Fatal(err)
	}
	if got := collect(t, rows); len(got) != 0 {
		t.Fatalf("DML query returned %d rows", len(got))
	}
	check("SELECT count(*) FROM t", "1")
}
