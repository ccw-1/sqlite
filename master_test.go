package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSchemaMasters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "master.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); CREATE INDEX i ON t(a); CREATE VIEW v AS SELECT a FROM t"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TEMP TABLE tt(x INT); CREATE TEMP VIEW tv AS SELECT x FROM tt; CREATE INDEX ti ON tt(x)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT type,name FROM sqlite_master WHERE name IN ('t','i','v') ORDER BY type,name",
		"SELECT name FROM sqlite_schema WHERE name='t'",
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
	for q, want := range map[string]string{
		"SELECT type,name FROM sqlite_temp_master ORDER BY type,name": "index|ti\ntable|tt\nview|tv",
		"SELECT name FROM sqlite_temp_schema WHERE name='tt'":         "tt",
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("%s: got %q want %q", q, got, want)
		}
	}
}
