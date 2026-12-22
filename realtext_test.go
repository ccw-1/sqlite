package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRealTextFormatting(t *testing.T) {
	if !oracleAtLeast(t, 3, 54) {
		t.Skip("oracle is older than 3.54")
	}

	path := filepath.Join(t.TempDir(), "rt.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT CAST(1704067200.5 AS TEXT), CAST(1.0 AS TEXT), CAST(0.0 AS TEXT)",
		"SELECT CAST(1e16 AS TEXT), CAST(1e17 AS TEXT), CAST(1e-4 AS TEXT), CAST(1e-5 AS TEXT), CAST(1e20 AS TEXT)",
		"SELECT CAST(0.1 AS TEXT), CAST(0.12345678901234568 AS TEXT), CAST(123456789012345.5 AS TEXT)",
		"SELECT CAST(-2.5 AS TEXT), CAST(1e-7 AS TEXT), CAST(1234567890123456.0 AS TEXT)",
		"SELECT CAST(1.0/3 AS TEXT), CAST(2.0/3 AS TEXT), CAST(1.0/7 AS TEXT), CAST(49.47 AS TEXT)",
		"SELECT CAST(3.141592653589793 AS TEXT), CAST(1.2345678901234567 AS TEXT), CAST(0.30000000000000004 AS TEXT)",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
