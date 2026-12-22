package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONBFunctions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jsonbf.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(x TEXT)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT json(jsonb_array(1,2,'x')) FROM t",
		"SELECT json(jsonb_object('a',1,'b',2)) FROM t",
		"SELECT json(jsonb_extract('{\"a\":[1,2]}','$.a')) FROM t",
		"SELECT typeof(jsonb_extract('{\"a\":[1,2]}','$.a')), jsonb_extract('{\"a\":1}','$.a') FROM t",
		"SELECT json(jsonb_set('{\"a\":1}','$.b',2)) FROM t",
		"SELECT json(jsonb_insert('{\"a\":1}','$.b',2)) FROM t",
		"SELECT json(jsonb_replace('{\"a\":1}','$.a',2)) FROM t",
		"SELECT json(jsonb_remove('{\"a\":1,\"b\":2}','$.a')) FROM t",
		"SELECT json(jsonb_patch('{\"a\":1}','{\"a\":2}')) FROM t",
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

func TestJSONBGroupAggregates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jsonbg.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, v INT, k TEXT); INSERT INTO t VALUES (1,1,'a'),(1,2,'b'),(2,3,'x')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT json(jsonb_group_array(v)) FROM t WHERE g=1",
		"SELECT g, json(jsonb_group_array(v)) FROM t GROUP BY g ORDER BY g",
		"SELECT json(jsonb_group_object(k,v)) FROM t",
		"SELECT typeof(jsonb_group_array(v)) FROM t",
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
