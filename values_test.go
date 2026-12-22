package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestValuesQueries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "values.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (9)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"VALUES (1),(2)",
		"SELECT * FROM (VALUES (1,'a'),(2,'b')) ORDER BY column1",
		"WITH c(x) AS (VALUES (1),(2)) SELECT x FROM c ORDER BY x",
		"WITH RECURSIVE c(x) AS (VALUES (1) UNION ALL SELECT x+1 FROM c WHERE x<3) SELECT x FROM c",
		"SELECT column1 FROM (VALUES (1),(2)) WHERE column1 > 1",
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
