package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestScalarMinMax(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mm.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT); INSERT INTO t VALUES (1,2),(3,1),(NULL,5)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT min(3,1), max(3,1), min('B','a'), max('B','a')",
		"SELECT min(a,b), max(a,b) FROM t ORDER BY a",
		"SELECT min(1,1.0), max(1,1.0)",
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
