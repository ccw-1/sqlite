package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMultiIndexOrPlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "or.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT); CREATE INDEX ia ON t(a); CREATE INDEX ib ON t(b); INSERT INTO t VALUES (1,2),(1,3),(4,2),(5,6)"); err != nil {
		t.Fatal(err)
	}
	q, err := parseSelect("SELECT a,b FROM t WHERE a=1 OR b=2 ORDER BY a,b")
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
	if plan == nil || len(plan.or) != 2 {
		t.Fatalf("plan = %+v, want two OR arms", plan)
	}
	rows, err := db.Query("SELECT a,b FROM t WHERE a=1 OR b=2 ORDER BY a,b")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := strings.TrimSpace(runSQLite(t, path, "SELECT a,b FROM t WHERE a=1 OR b=2 ORDER BY a,b;"))
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	// A row matching both branches must appear once.
	rows, err = db.Query("SELECT count(*) FROM t WHERE a=1 OR b=2")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "3" {
		t.Fatalf("count = %s, want 3", got)
	}
}
