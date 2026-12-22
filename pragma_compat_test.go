package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCompatibilityPragmas(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "pc.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	names := []string{
		"analysis_limit", "automatic_index", "cache_spill", "case_sensitive_like",
		"cell_size_check", "checkpoint_fullfsync", "count_changes",
		"default_cache_size", "defer_foreign_keys", "empty_result_callbacks",
		"full_column_names", "fullfsync", "hard_heap_limit",
		"ignore_check_constraints", "legacy_alter_table", "read_uncommitted",
		"reverse_unordered_selects", "short_column_names", "soft_heap_limit",
		"threads",
	}
	for _, name := range names {
		if _, err := db.Query("PRAGMA " + name); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if _, err := db.Exec("PRAGMA " + name + "=0"); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		rows, err := db.Query("PRAGMA " + name)
		if err != nil {
			t.Fatalf("read back %s: %v", name, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "0" {
			t.Fatalf("%s read back %q", name, got)
		}
	}
	if _, err := db.Exec("PRAGMA temp_store_directory='/tmp'"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("PRAGMA temp_store_directory")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "/tmp" {
		t.Fatalf("temp_store_directory %q", got)
	}
	if _, err := db.Query("PRAGMA shrink_memory"); err != nil {
		t.Fatal(err)
	}
}
