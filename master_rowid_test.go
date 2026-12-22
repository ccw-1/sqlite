package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMasterRowid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mr.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		"CREATE TABLE t(a INT)",
		"CREATE INDEX i ON t(a)",
		"CREATE TEMP TABLE tt(a INT)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	queries := []string{
		"SELECT rowid,name,type FROM sqlite_master ORDER BY rowid",
		"SELECT rowid,name,type FROM temp.sqlite_master ORDER BY rowid",
		"SELECT name FROM sqlite_master WHERE rowid=1",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		setup := ""
		if strings.Contains(q, "temp.sqlite_master") {
			setup = "CREATE TEMP TABLE tt(a INT); "
		}
		want := strings.TrimSpace(runSQLite(t, path, setup+q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
