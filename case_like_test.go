package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCaseSensitiveLike(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "like.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a TEXT); INSERT INTO t VALUES ('A'),('a'),('B')"); err != nil {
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
	check("SELECT 'A' LIKE 'a', 'A' GLOB 'a'", "1|0")
	check("SELECT count(*) FROM t WHERE a LIKE 'a'", "2")
	if _, err := db.Exec("PRAGMA case_sensitive_like=ON"); err != nil {
		t.Fatal(err)
	}
	check("SELECT 'A' LIKE 'a', 'A' GLOB 'a'", "0|0")
	check("SELECT count(*) FROM t WHERE a LIKE 'a'", "1")
	check("SELECT count(*) FROM t WHERE a NOT LIKE 'a'", "2")
	if _, err := db.Exec("PRAGMA case_sensitive_like=OFF"); err != nil {
		t.Fatal(err)
	}
	check("SELECT count(*) FROM t WHERE a LIKE 'a'", "2")
}
