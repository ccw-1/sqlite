package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONBJSON5Raw(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j5b.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT hex(jsonb('0x10'))`,
		`SELECT hex(jsonb('-0x10'))`,
		`SELECT hex(jsonb('0X1f'))`,
		`SELECT hex(jsonb('+1'))`,
		`SELECT hex(jsonb('.5'))`,
		`SELECT hex(jsonb('1.'))`,
		`SELECT hex(jsonb('1e2'))`,
		`SELECT hex(jsonb('1E2'))`,
		`SELECT hex(jsonb('Infinity'))`,
		`SELECT hex(jsonb('-Infinity'))`,
		`SELECT hex(jsonb('NaN'))`,
		`SELECT hex(jsonb('{a:1}'))`,
		`SELECT hex(jsonb('{a:1,}'))`,
		`SELECT hex(jsonb('[1,]'))`,
		`SELECT hex(jsonb(char(39)||'a'||char(39)))`,
		`SELECT hex(jsonb(char(39)||'a\nb'||char(39)))`,
		`SELECT hex(jsonb(char(39)||'a\x41b'||char(39)))`,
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
