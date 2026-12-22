package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTableFunctionRowid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tfr.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (10),(20)"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"CREATE VIRTUAL TABLE ds USING dbstat",
		"CREATE VIRTUAL TABLE dp USING sqlite_dbpage",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	queries := []string{
		"SELECT rowid,key,value FROM json_each('[10,20]') ORDER BY rowid",
		"SELECT rowid,key,parent FROM json_tree('{\"a\":1}') ORDER BY rowid",
		"SELECT rowid,value FROM generate_series(1,3) ORDER BY rowid",
		"SELECT * FROM generate_series(1,1)",
		"SELECT count(*), sum(t.a) FROM json_each('[1]') AS j, t",
		"SELECT rowid,pageno,name FROM ds ORDER BY rowid",
		"SELECT rowid,pgno FROM dp ORDER BY rowid",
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
