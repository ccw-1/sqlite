package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSynchronousModes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{0, 1, 2, 3} {
		if _, err := db.Exec("PRAGMA synchronous=" + itoaSync(n)); err != nil {
			t.Fatal(err)
		}
		rows, err := db.Query("PRAGMA synchronous")
		if err != nil {
			t.Fatal(err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		if got != itoaSync(n) {
			t.Fatalf("synchronous = %q want %d", got, n)
		}
	}
	if _, err := db.Exec("PRAGMA synchronous=OFF; CREATE TABLE t(a); INSERT INTO t VALUES (1),(2)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("rows = %q", got)
	}
}

func itoaSync(n int) string {
	return string(rune('0' + n))
}
