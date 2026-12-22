package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestBitwiseOperators(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bit.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT 1|2&3, 1&3|4, 1|3&4`,
		`SELECT 1+2&3, 1&2+3`,
		`SELECT 1<<2+1, (1<<2)+1`,
		`SELECT ~5, ~5.7, ~'5x', ~NULL`,
		`SELECT 8<<-1, -8>>1, 8>>-1, 1<<64, -1>>64, -1<<64`,
		`SELECT NULL&1, NULL|1, NULL<<1`,
		`SELECT +5, +'6x', -'6x'`,
		`SELECT typeof(3&1), typeof(3.9&1), typeof('3'&1)`,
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
