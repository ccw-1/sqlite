package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONPathQuotedAndRelative(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jp.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT json_extract('{"a b":1,"a.b":2,"q\"x":3}', '$."a b"')`,
		`SELECT json_extract('{"a b":1,"a.b":2}', '$."a.b"')`,
		"SELECT json_extract('[1,2,3]','$[#-1]'), json_extract('[1,2,3]','$[#-2]')",
		`SELECT json_set('[1,2]','$[#-1]',9)`,
		`SELECT json_set('{}','$."a b"',7)`,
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
