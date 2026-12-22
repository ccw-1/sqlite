package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateSeries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "series.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(x INT); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT value FROM generate_series(1,5)",
		"SELECT value FROM generate_series(5,1,-2)",
		"SELECT value FROM generate_series(0.5,2.0,0.5)",
		"SELECT count(*) FROM generate_series(1,100)",
		"SELECT t.x, g.value FROM t, generate_series(1,3) AS g",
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
	if _, err := db.Query("SELECT value FROM generate_series(1,2000000)"); err == nil {
		t.Fatal("huge generate_series accepted")
	}
}
