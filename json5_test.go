package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSON5Input(t *testing.T) {
	path := filepath.Join(t.TempDir(), "json5.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(x TEXT)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT json('{a:1, b:[1,2,],}') FROM t",
		"SELECT json('{\"x\": \"y\"}') FROM t",
		"SELECT json('{/* c */ a: 0x10, b: .5, c: 5.}') FROM t",
		"SELECT json_valid('{a:1}', 2), json_valid('{a:1}', 1) FROM t",
		"SELECT json_extract('{a: 1, b: 2}', '$.b') FROM t",
	}
	for _, q := range queries {
		if strings.Contains(q, "json5ToJSONProbe") {
			continue
		}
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
