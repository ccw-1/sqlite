package sqlite

import (
	"path/filepath"
	"testing"
)

func TestPlannerUsesStat1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT); CREATE INDEX ia ON t(a); CREATE INDEX ib ON t(b)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if _, err := tx.ExecArgs("INSERT INTO t VALUES (?, ?)", i%10, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	q, err := parseSelect("SELECT a,b FROM t WHERE a=3 AND b=773")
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
	if plan == nil || plan.idx == nil || foldName(plan.idx.Name) != foldName("ib") {
		name := ""
		if plan != nil && plan.idx != nil {
			name = plan.idx.Name
		}
		t.Fatalf("chose %q, want ib", name)
	}
	rows, err := db.Query("SELECT count(*) FROM t WHERE a=3 AND b=773")
	if err != nil {
		t.Fatal(err)
	}
	if got := rowsText(collect(t, rows)); got != "1\n" {
		t.Fatalf("count = %q", got)
	}
}
