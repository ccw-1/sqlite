package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowFunctions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "window.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); INSERT INTO t VALUES (1,'x'),(2,'x'),(3,'y'),(4,'y'),(5,'y')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a, row_number() OVER (ORDER BY a) FROM t ORDER BY a",
		"SELECT a, b, row_number() OVER (PARTITION BY b ORDER BY a) FROM t ORDER BY a",
		"SELECT a, rank() OVER (ORDER BY b), dense_rank() OVER (ORDER BY b) FROM t ORDER BY a",
		"SELECT a, sum(a) OVER (), count(*) OVER (), avg(a) OVER () FROM t ORDER BY a",
		"SELECT a, b, sum(a) OVER (PARTITION BY b ORDER BY a) FROM t ORDER BY a",
		"SELECT a, b, min(a) OVER (PARTITION BY b), max(a) OVER (PARTITION BY b) FROM t ORDER BY a",
		"SELECT a, lag(a) OVER (ORDER BY a), lead(a) OVER (ORDER BY a), lag(a,2,0) OVER (ORDER BY a) FROM t ORDER BY a",
		"SELECT a, first_value(a) OVER (PARTITION BY b ORDER BY a), last_value(a) OVER (PARTITION BY b ORDER BY a), nth_value(a,2) OVER (PARTITION BY b ORDER BY a) FROM t ORDER BY a",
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
