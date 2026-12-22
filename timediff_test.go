package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTimediff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "td.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT timediff('2024-03-05','2024-01-01')",
		"SELECT timediff('2024-01-01','2024-03-05')",
		"SELECT timediff('2024-03-05 07:08:09','2024-03-05 06:07:08')",
		"SELECT timediff('2024-02-29','2023-02-28')",
		"SELECT timediff('2023-02-28','2024-02-29')",
		"SELECT timediff('2024-03-31','2024-02-29')",
		"SELECT timediff('2024-01-01 00:00:00.500','2024-01-01 00:00:00')",
		"SELECT timediff('2024-01-01','2024-01-01')",
		"SELECT timediff(NULL,'2024-01-01')",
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
