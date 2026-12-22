package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestHeapLimitPragmas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "heap.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defer func() {
		db.Exec("PRAGMA soft_heap_limit=0")
		db.Exec("PRAGMA hard_heap_limit=0")
	}()
	for _, q := range []string{
		"PRAGMA soft_heap_limit",
		"PRAGMA hard_heap_limit",
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "0" {
			t.Errorf("%s default: %q", q, got)
		}
	}
	if _, err := db.Exec("PRAGMA soft_heap_limit=1099511627776"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA hard_heap_limit=549755813888"); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]string{
		"PRAGMA soft_heap_limit": "1099511627776",
		"PRAGMA hard_heap_limit": "549755813888",
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("%s: got %q want %q", q, got, want)
		}
	}
	if _, err := db.Exec("PRAGMA soft_heap_limit=0"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA hard_heap_limit=0"); err != nil {
		t.Fatal(err)
	}
}
