package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONFunctions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "json.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT json_valid('{\"a\":1}'), json_valid('{bad') FROM t LIMIT 1",
		"SELECT json_type('{\"a\":[1,true,null]}','$.a'), json_type('{\"a\":1}','$.a'), json_extract('{\"a\":1}','$.a') FROM t LIMIT 1",
		"SELECT json_quote('x'), json_array(1,'x',NULL), json_object('a',1) FROM t LIMIT 1",
		"SELECT json(' { \"a\" : 1 } ') FROM t LIMIT 1",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := rowsText(collect(t, rows))
		want := runSQLite(t, path, q+";")
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
