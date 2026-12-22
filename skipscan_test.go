package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSkipScan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skip.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT, c TEXT); CREATE INDEX iab ON t(a,b); INSERT INTO t VALUES (1,7,'x'),(2,7,'y'),(3,8,'z'),(4,7,'w')"); err != nil {
		t.Fatal(err)
	}
	q, err := parseSelect("SELECT a,b,c FROM t WHERE b=7")
	if err != nil {
		t.Fatal(err)
	}
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.resolve(tab); err != nil {
		t.Fatal(err)
	}
	plan, err := db.chooseIndex(q, tab)
	if err != nil {
		t.Fatal(err)
	}
	if plan == nil || plan.skip != 1 {
		t.Fatalf("plan = %+v, want skip scan on column 1", plan)
	}
	sql := "SELECT a,b,c FROM t WHERE b=7 ORDER BY a"
	rows, err := db.Query(sql)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := strings.TrimSpace(runSQLite(t, path, sql+";"))
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
