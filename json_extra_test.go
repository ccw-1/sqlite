package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONPrettyAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jsonextra.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(x TEXT)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT json_pretty('{\"a\":1,\"b\":[1,2],\"c\":{\"d\":true}}') FROM t",
		"SELECT json_pretty('[1,2]', '--') FROM t",
		"SELECT json_error_position('{\"a\":1}'), json_error_position('{\"a\":}') FROM t",
		"SELECT json_valid('1',1), json_valid('1',2), json_valid('{}',1), json_valid('{}',4) FROM t",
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
