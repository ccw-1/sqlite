package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONEachIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jeid.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT key,id,parent,fullkey,path,type,value FROM json_each('{"a":[10,20],"b":30}') ORDER BY id`,
		`SELECT key,id,parent,fullkey,path,type FROM json_tree('{"a":[10,20],"b":30}') ORDER BY id`,
		`SELECT key,id,parent,fullkey,path,type FROM json_each('{"a":[10,20],"b":30}','$.a') ORDER BY id`,
		`SELECT key,id,parent,fullkey,path,type FROM json_tree('{"a":[10,20],"b":30}','$.a') ORDER BY id`,
		`SELECT key,id,parent,fullkey,path,type,value FROM json_each('[10,20]') ORDER BY id`,
		`SELECT key,id,parent,fullkey,path,type FROM json_tree('[10,20]') ORDER BY id`,
		`SELECT key,id,parent,fullkey,path,type,value FROM json_each('5')`,
		`SELECT key,id,parent,fullkey,path,type,value FROM json_each('{"a":5}','$.a')`,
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
