package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTempStoreDirectoryAndShrink(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "pt.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, v TEXT); INSERT INTO t VALUES (1,'a'),(1,'b'),(2,'c')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA temp_store_directory='" + dir + "'"); err != nil {
		t.Fatal(err)
	}
	db.SetGroupSpillGroups(1)
	rows, err := db.Query("SELECT g, group_concat(v, '-') FROM t GROUP BY g ORDER BY g")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1|a-b\n2|c" {
		t.Fatalf("spill rows %q", got)
	}
	if _, err := db.Exec("PRAGMA default_cache_size=1234"); err != nil {
		t.Fatal(err)
	}
	if rows, err := db.Query("PRAGMA default_cache_size"); err != nil {
		t.Fatal(err)
	} else if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1234" {
		t.Fatalf("default_cache_size %q", got)
	}
	if _, err := db.Exec("PRAGMA shrink_memory"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("PRAGMA shrink_memory"); err != nil {
		t.Fatal(err)
	}
}
