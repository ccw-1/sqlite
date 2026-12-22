package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONArrowAndArrayLength(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ja.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT json_array_length('[1,2,3]'), json_array_length('[1,2,3]','$'), json_array_length('{\"a\":[1,2]}','$.a'), json_array_length('{\"a\":1}','$.a')",
		"SELECT if(1,2,3), if(0,2,3), if(NULL,2,3)",
		"SELECT '{\"a\":[1,2],\"b\":\"x\",\"c\":1}' -> 'a', '{\"a\":[1,2]}' ->> 'a', '{\"b\":\"x\"}' -> 'b', '{\"b\":\"x\"}' ->> 'b'",
		"SELECT '[10,20]' -> 1, '[10,20]' ->> 1, '{\"a\":null}' -> 'a', '{\"a\":null}' ->> 'a', '{\"a\":true}' -> 'a', '{\"a\":true}' ->> 'a'",
		"SELECT '{\"a\":{\"b\":2}}' -> 'a' ->> 'b'",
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
