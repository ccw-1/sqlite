package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSubsecAndAuto(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT datetime('2024-01-01 12:34:56.123456','subsec')",
		"SELECT time('2024-01-01 12:34:56.123456','subsec')",
		"SELECT date('2024-01-01 12:34:56.123456','subsec')",
		"SELECT printf('%.3f', unixepoch('2024-01-01 00:00:00.5','subsec'))",
		"SELECT strftime('%s','2024-01-01 00:00:00.5','subsec')",
		"SELECT datetime(1700000000,'auto')",
		"SELECT datetime(1700000000000,'auto')",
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
