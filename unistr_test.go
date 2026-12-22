package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUnistrFunctions(t *testing.T) {
	if !oracleAtLeast(t, 3, 50) {
		t.Skip("oracle has no unistr")
	}
	path := filepath.Join(t.TempDir(), "u.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT hex(unistr('a\0041b'))`,
		`SELECT hex(unistr('\u0041'))`,
		`SELECT hex(unistr('\U0001F600'))`,
		`SELECT hex(unistr('\+01F600'))`,
		`SELECT hex(unistr('\\'))`,
		`SELECT hex(unistr('\uD83D\uDE00'))`,
		`SELECT unistr_quote('a'||char(10)||'b')`,
		`SELECT unistr_quote('a'||char(9)||'b')`,
		`SELECT unistr_quote('a\b'||char(10))`,
		`SELECT unistr_quote('a''b')`,
		`SELECT unistr_quote(1)`,
		`SELECT unistr_quote(x'41')`,
		`SELECT substring('abcdef',2,3)`,
		`SELECT DISTINCT name FROM pragma_function_list WHERE name IN ('unistr','unistr_quote','substring') ORDER BY name`,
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
