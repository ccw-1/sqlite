package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestImplicitSelectAliases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sa.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT); INSERT INTO t VALUES (1,10),(1,20),(2,30)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a x FROM t ORDER BY x",
		"SELECT a+1 x FROM t ORDER BY x",
		"SELECT count(*) c FROM t",
		"SELECT a AS x, count(*) c FROM t GROUP BY x ORDER BY c DESC, x",
		"SELECT a \"quoted alias\" FROM t ORDER BY \"quoted alias\"",
		"SELECT a x, b y FROM t ORDER BY y DESC LIMIT 2",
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
