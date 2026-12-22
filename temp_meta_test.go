package sqlite

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestTempSchemaMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tm.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE m(a INT)"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"CREATE TEMP TABLE t(a INT, b TEXT)",
		"CREATE INDEX temp.i ON t(a)",
		"CREATE TEMP VIEW v AS SELECT a FROM t",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	queries := []string{
		"SELECT name,type FROM temp.sqlite_master ORDER BY name",
		"PRAGMA temp.table_info(t)",
		"PRAGMA temp.index_list(t)",
		"SELECT schema,name,type,ncol FROM pragma_table_list WHERE schema='temp' ORDER BY name",
		"PRAGMA main.table_info(m)",
		"SELECT schema,name,type FROM pragma_table_list WHERE schema='main' ORDER BY name",
		"PRAGMA main.table_list",
		"PRAGMA temp.table_list",
	}
	setup := "CREATE TABLE IF NOT EXISTS m(a INT); CREATE TEMP TABLE t(a INT, b TEXT); CREATE INDEX temp.i ON t(a); CREATE TEMP VIEW v AS SELECT a FROM t;"
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, setup+" "+q+";"))
		if strings.HasPrefix(q, "PRAGMA main.table_list") || strings.HasPrefix(q, "PRAGMA temp.table_list") {
			got, want = sortedLines(got), sortedLines(want)
		}
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}

func sortedLines(s string) string {
	lines := strings.Split(s, "\n")
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}
