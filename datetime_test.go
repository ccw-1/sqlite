package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDateTimeFunctions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dt.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT date('2020-01-02'), time('2020-01-02 03:04:05'), datetime('2020-01-02 03:04:05') FROM t LIMIT 1",
		"SELECT unixepoch('2020-01-02 00:00:00'), strftime('%Y-%m-%d %H:%M:%S','2020-01-02 03:04:05') FROM t LIMIT 1",
		"SELECT date('2020-01-31','+1 month'), date('2020-01-02','start of month'), date('2020-01-02','+2 days') FROM t LIMIT 1",
		"SELECT date('2020-01-02','weekday 1'), strftime('%j %w %u','2020-01-02') FROM t LIMIT 1",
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
