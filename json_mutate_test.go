package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONMutations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jsonm.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(x TEXT)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT json_set('{\"a\":1}', '$.a', 2) FROM t",
		"SELECT json_set('{\"a\":1}', '$.b', 2) FROM t",
		"SELECT json_insert('{\"a\":1}', '$.a', 2) FROM t",
		"SELECT json_replace('{\"a\":1}', '$.a', 2) FROM t",
		"SELECT json_remove('{\"a\":1,\"b\":2}', '$.a') FROM t",
		"SELECT json_set('[1,2]', '$[0]', 9) FROM t",
		"SELECT json_set('[1,2]', '$[#]', 9) FROM t",
		"SELECT json_patch('{\"a\":1,\"b\":2}', '{\"a\":3,\"b\":null}') FROM t",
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
