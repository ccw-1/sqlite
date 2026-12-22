package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONBRawSpelling(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jr.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT hex(jsonb('"a\nb"'))`,
		`SELECT hex(jsonb('"a\u0041b"'))`,
		`SELECT hex(jsonb('{"a":1,"b":2}'))`,
		`SELECT hex(jsonb('1.0'))`,
		`SELECT hex(jsonb('1e2'))`,
		`SELECT hex(jsonb(jsonb('{"x":"a\nb"}')))`,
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
