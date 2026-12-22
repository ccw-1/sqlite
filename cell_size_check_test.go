package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCellSizeCheckPragma(t *testing.T) {
	path := filepath.Join(t.TempDir(), "csc.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1),(2),(3)"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"PRAGMA cell_size_check=ON", "PRAGMA cell_size_check", "SELECT count(*) FROM t", "PRAGMA cell_size_check=OFF", "PRAGMA cell_size_check"} {
		if strings.HasPrefix(q, "SELECT") {
			rows, err := db.Query(q)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "3" {
				t.Fatalf("%s: %q", q, got)
			}
			continue
		}
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}
