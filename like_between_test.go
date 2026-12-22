package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestLikeGlobBetween(t *testing.T) {
	path := filepath.Join(t.TempDir(), "like.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT, c REAL); INSERT INTO t VALUES (1,'Alpha',1.5),(2,'beta',2.5),(3,'a%b',3.5),(4,NULL,NULL)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a FROM t WHERE b LIKE 'a%' ORDER BY a",
		"SELECT a FROM t WHERE b LIKE '%a' ORDER BY a",
		"SELECT a FROM t WHERE b LIKE '_eta' ORDER BY a",
		"SELECT a FROM t WHERE b NOT LIKE 'a%' ORDER BY a",
		"SELECT a FROM t WHERE b LIKE 'a\\%b' ESCAPE '\\' ORDER BY a",
		"SELECT a FROM t WHERE b GLOB 'a*' ORDER BY a",
		"SELECT a FROM t WHERE a BETWEEN 2 AND 3 ORDER BY a",
		"SELECT a FROM t WHERE a NOT BETWEEN 2 AND 3 ORDER BY a",
		"SELECT a FROM t WHERE c BETWEEN 1.5 AND 2.5 ORDER BY a",
		"SELECT a, CASE WHEN b LIKE 'a%' THEN 1 ELSE 0 END FROM t ORDER BY a",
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
	if _, err := db.Exec("UPDATE t SET c = 9 WHERE b LIKE 'a%'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t WHERE a BETWEEN 2 AND 3"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|9") || strings.Contains(out, "2|") || strings.Contains(out, "3|") {
		t.Fatalf("like/between DML:\n%s", out)
	}
}
