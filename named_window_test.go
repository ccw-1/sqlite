package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestNamedWindows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nw.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, k INT, v INT); INSERT INTO t VALUES (1,1,10),(1,2,20),(2,1,30),(2,2,40)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT g,k,sum(v) OVER w FROM t WINDOW w AS (PARTITION BY g ORDER BY k) ORDER BY g,k",
		"SELECT g,k,sum(v) OVER w FROM t WINDOW w AS (ORDER BY k ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) ORDER BY g,k",
		"SELECT g,k,sum(v) OVER w, count(*) OVER w FROM t WINDOW w AS (PARTITION BY g) ORDER BY g,k",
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
	if _, err := db.Query("SELECT sum(v) OVER nope FROM t"); err == nil {
		t.Fatal("missing named window accepted")
	}
}
