package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPragmaTableListRowid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tl.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); CREATE INDEX ti ON t(a)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT rowid,name FROM pragma_table_list ORDER BY rowid",
		"SELECT rowid,name FROM pragma_table_list WHERE rowid=1",
		"SELECT * FROM pragma_table_list WHERE name='t'",
		"SELECT rowid,name FROM pragma_table_info('t') ORDER BY rowid",
		"SELECT rowid,name FROM pragma_index_list('t') ORDER BY rowid",
		"SELECT rowid,seq,name FROM pragma_database_list ORDER BY rowid",
		"SELECT count(*), min(rowid), max(rowid) FROM pragma_collation_list",
		"SELECT name FROM pragma_collation_list ORDER BY name",
		"SELECT name FROM pragma_function_list WHERE name IN ('abs','json') ORDER BY name",
		"SELECT count(*), sum(t.a) FROM pragma_table_list AS p, t WHERE p.name='t'",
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
