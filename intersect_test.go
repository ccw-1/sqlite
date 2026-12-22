package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func intersectFixture(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "int.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b INTEGER, c TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	for i := 0; i < 2000; i++ {
		if err := tx.InsertRowid("t", int64(i+1), Null(), Int(int64(i%50)), Int(int64(i/50)), Text(fmt.Sprintf("v%04d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE INDEX ia ON t(a); CREATE INDEX ib ON t(b)"); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestIndexIntersection(t *testing.T) {
	db := intersectFixture(t)
	defer db.Close()
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	// ORDER BY id lets one index supply the order, so the plan becomes a single
	// ordered scan (as the C library chooses); without it the two equalities
	// intersect.
	q, err := parseSelect("SELECT id FROM t WHERE a=7 AND b=10")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.resolve(tab); err != nil {
		t.Fatal(err)
	}
	plan, err := db.chooseIndex(q, tab)
	if err != nil || plan == nil {
		t.Fatalf("plan: %v %v", plan, err)
	}
	if len(plan.intersect) != 2 {
		t.Fatalf("intersection plan has %d indexes", len(plan.intersect))
	}
	queries := []string{
		"SELECT id,c FROM t WHERE a=7 AND b=10 ORDER BY id",
		"SELECT count(*) FROM t WHERE a=7 AND b=10",
		"SELECT id FROM t WHERE a=7 AND b>=10 AND b<20 ORDER BY b,id",
		"SELECT id FROM t WHERE a=7 AND b=10 AND c='v0007' ORDER BY id",
	}
	for _, sql := range queries {
		rows, err := db.Query(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		got := rowsText(collect(t, rows))
		want := runSQLite(t, db.Path(), sql+"\n")
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", sql, got, want)
		}
	}
}

func TestCompositeBeatsIntersection(t *testing.T) {
	db := intersectFixture(t)
	defer db.Close()
	if _, err := db.Exec("CREATE INDEX iab ON t(a,b)"); err != nil {
		t.Fatal(err)
	}
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	q, err := parseSelect("SELECT id FROM t WHERE a=7 AND b=10")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.resolve(tab); err != nil {
		t.Fatal(err)
	}
	plan, err := db.chooseIndex(q, tab)
	if err != nil || plan == nil {
		t.Fatalf("plan: %v %v", plan, err)
	}
	if len(plan.intersect) != 0 || plan.idx.Name != "iab" {
		t.Fatalf("chose %s with %d intersections", plan.idx.Name, len(plan.intersect))
	}
}
