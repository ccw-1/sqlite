package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWithoutRowidUsesSecondaryIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wrip.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT PRIMARY KEY, b INT, c TEXT) WITHOUT ROWID; CREATE INDEX ib ON t(b); INSERT INTO t VALUES (1,20,'x'),(2,10,'y'),(3,20,'z')"); err != nil {
		t.Fatal(err)
	}
	q, err := parseSelect("SELECT a,b FROM t WHERE b=20 ORDER BY a")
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
	if plan == nil || plan.idx == nil || !plan.withoutRowid || plan.idx.Name != "ib" || !plan.cover {
		t.Fatalf("plan = %+v", plan)
	}
	sql := "SELECT a,b FROM t WHERE b=20 ORDER BY a"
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
