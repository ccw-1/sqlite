package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDerivedOrderLimitJoin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dj.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := `CREATE TABLE t(a INT,b INT); INSERT INTO t VALUES (1,10),(2,20),(3,30),(2,21);
CREATE VIEW v AS SELECT a,b FROM t ORDER BY b DESC LIMIT 2;`
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT v.a,v.b,u.b FROM v JOIN t u ON v.a=u.a ORDER BY v.a,u.b",
		"SELECT x.a,x.b,u.b FROM (SELECT a,b FROM t ORDER BY b DESC LIMIT 2) x JOIN t u ON x.a=u.a ORDER BY x.a,u.b",
		"SELECT * FROM v JOIN (SELECT a,count(*) c FROM t GROUP BY a ORDER BY c DESC,a DESC LIMIT 2) g ON v.a=g.a ORDER BY v.a",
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
