package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPragmaTableFunctions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pf.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); CREATE INDEX ib ON t(b)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT name, type FROM pragma_table_info('t') ORDER BY cid",
		"SELECT name FROM pragma_index_list('t')",
		"SELECT name FROM pragma_index_info('ib')",
		"SELECT name FROM pragma_collation_list() WHERE name IN ('BINARY','NOCASE','RTRIM') ORDER BY name",
		"SELECT name FROM pragma_database_list",
		"SELECT name FROM pragma_table_list WHERE name='t'",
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
