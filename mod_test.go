package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestModuloOperator(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mod.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT 7%4, typeof(7%4)`,
		`SELECT -7%4, typeof(-7%4)`,
		`SELECT 7.5%2, typeof(7.5%2)`,
		`SELECT '7'%4, typeof('7'%4)`,
		`SELECT 7%NULL, 7%0, 7.5%0`,
		`SELECT 7%4*2`,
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
