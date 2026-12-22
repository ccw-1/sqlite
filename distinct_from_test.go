package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestIsDistinctFrom(t *testing.T) {
	path := filepath.Join(t.TempDir(), "distinctfrom.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT); INSERT INTO t VALUES (1,1),(1,2),(NULL,NULL),(NULL,1)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a, b, a IS DISTINCT FROM b, a IS NOT DISTINCT FROM b FROM t",
		"SELECT count(*) FROM t WHERE a IS DISTINCT FROM b",
		"SELECT count(*) FROM t WHERE a IS NOT DISTINCT FROM b",
		"SELECT NULL IS DISTINCT FROM NULL, NULL IS NOT DISTINCT FROM NULL",
		"SELECT 1 IS DISTINCT FROM NULL, 1 IS NOT DISTINCT FROM 1",
		"SELECT a IS DISTINCT FROM 1 FROM t",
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
