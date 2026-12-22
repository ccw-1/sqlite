package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestConcatOperator(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cat.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT 'a'||'b'`,
		`SELECT 1||2`,
		`SELECT 1.5||'x'`,
		`SELECT NULL||'x', 'x'||NULL`,
		`SELECT 'a'||1||2`,
		`SELECT 1+2||'x'`,
		`SELECT 'a'||1*2`,
		`SELECT x'41'||x'42'`,
		`SELECT hex('a'||char(0)||'b')`,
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
