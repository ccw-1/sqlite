package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCaseExpressions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "case.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); INSERT INTO t VALUES (1,'one'),(2,'two'),(3,NULL)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a, CASE a WHEN 1 THEN 'ONE' WHEN 2 THEN 'TWO' ELSE 'OTHER' END FROM t ORDER BY a",
		"SELECT a, CASE WHEN a > 1 THEN b ELSE 'small' END FROM t ORDER BY a",
		"SELECT CASE WHEN b IS NULL THEN 'null' ELSE b END FROM t ORDER BY a",
		"SELECT a FROM t WHERE CASE WHEN a = 2 THEN 1 ELSE 0 END = 1",
		"SELECT CASE WHEN a = 1 THEN CASE WHEN b = 'one' THEN 10 ELSE 20 END ELSE 30 END FROM t ORDER BY a",
		"SELECT a, CASE WHEN count(*) > 0 THEN 'yes' ELSE 'no' END FROM t GROUP BY a ORDER BY a",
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
	if _, err := db.Exec("UPDATE t SET b = CASE a WHEN 1 THEN 'first' ELSE 'rest' END"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|first") || !strings.Contains(out, "2|rest") {
		t.Fatalf("case update:\n%s", out)
	}
}
