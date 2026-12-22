package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jsonb.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(x TEXT)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT typeof(jsonb('{\"a\":1}')), json(jsonb('{\"a\":1}')) FROM t",
		"SELECT hex(jsonb('1')), hex(jsonb('null')), hex(jsonb('true')), hex(jsonb('\"x\"')) FROM t",
		"SELECT hex(jsonb('{\"a\":[1,2]}')) FROM t",
		"SELECT json_valid(jsonb('{\"a\":1}'), 4), json_valid(jsonb('{\"a\":1}'), 1) FROM t",
		"SELECT json_extract(jsonb('{\"a\":[1,2]}'), '$.a[1]') FROM t",
		"SELECT key, value, type FROM json_each(jsonb('{\"a\":1,\"b\":2}')) ORDER BY key",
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
