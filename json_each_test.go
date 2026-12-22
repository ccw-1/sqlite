package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONEach(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jsoneach.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(x TEXT); INSERT INTO t VALUES ('{\"a\":1,\"b\":[2,3]}')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT key, value, type, atom, fullkey, path FROM json_each('{\"a\":1,\"b\":[2,3]}') ORDER BY fullkey",
		"SELECT key, value, type, atom, fullkey, path FROM json_tree('{\"a\":1,\"b\":[2,3]}') ORDER BY fullkey",
		"SELECT key, value, type, atom, fullkey, path FROM json_each('[4,5]') ORDER BY fullkey",
		"SELECT key, value, type, atom, fullkey, path FROM json_each('5')",
		"SELECT key, value, type, atom, fullkey, path FROM json_each('{\"a\":1,\"b\":[2,3]}', '$.b') ORDER BY fullkey",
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
