package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestVirtualTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "virt.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE VIRTUAL TABLE g USING generate_series(1,3)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT value FROM g")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1\n2\n3" {
		t.Fatalf("series %q", got)
	}
	if _, err := db.Exec("CREATE VIRTUAL TABLE IF NOT EXISTS g USING generate_series(1,2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE VIRTUAL TABLE j USING json_each('[1,2]')"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT key, value FROM j ORDER BY key")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "0|1\n1|2" {
		t.Fatalf("json %q", got)
	}
	if _, err := db.Exec("DROP TABLE g"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("SELECT * FROM g"); err == nil {
		t.Fatal("dropped virtual table still queryable")
	}
}
