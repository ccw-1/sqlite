package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func plannerFixture(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plan.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		if err := tx.InsertRowid("t", int64(i+1), Null(), Text(fmt.Sprintf("k%05d", i)), Int(int64(i%100))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE INDEX ib ON t(b)"); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestPlannerChoosesIndex(t *testing.T) {
	db := plannerFixture(t)
	defer db.Close()
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"SELECT a,b FROM t WHERE b = 'k01234'",
		"SELECT a,b FROM t WHERE b >= 'k01000' AND b < 'k01010' ORDER BY b",
		"SELECT a,b FROM t ORDER BY b LIMIT 10",
	} {
		q, err := parseSelect(sql)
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
		if plan == nil {
			t.Errorf("no index plan for %s", sql)
		}
	}
}

func TestIndexQueryResults(t *testing.T) {
	db := plannerFixture(t)
	defer db.Close()
	queries := []string{
		"SELECT a,b FROM t WHERE b = 'k01234'",
		"SELECT a,b FROM t WHERE b >= 'k01000' AND b < 'k01010' ORDER BY b",
		"SELECT a,b FROM t ORDER BY b LIMIT 25",
		"SELECT a,b FROM t WHERE b > 'k04990' ORDER BY b",
		"SELECT count(*) FROM t WHERE b >= 'k01000' AND b < 'k02000'",
		"SELECT a,b FROM t WHERE b >= 'k01000' AND b < 'k02000' ORDER BY b DESC",
	}
	for _, sql := range queries {
		rows, err := db.Query(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		got := collect(t, rows)
		ref := runSQLite(t, db.Path(), sql+"\n")
		if len(got) == 0 {
			// Reference may also be empty; compare only non-empty to keep the
			// formatting simple.
			if strings.TrimSpace(ref) != "" {
				t.Errorf("%s: no rows, reference %q", sql, ref)
			}
			continue
		}
		var b strings.Builder
		for _, r := range got {
			for i, v := range r {
				if i > 0 {
					b.WriteByte('|')
				}
				switch v.Kind {
				case KindNull:
					b.WriteString("")
				case KindInt:
					fmt.Fprintf(&b, "%d", v.Int)
				case KindFloat:
					fmt.Fprintf(&b, "%g", v.Float)
				default:
					b.Write(v.Bytes)
				}
			}
			b.WriteByte('\n')
		}
		if strings.TrimSpace(b.String()) != strings.TrimSpace(ref) {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", sql, b.String(), ref)
		}
	}
}

func TestCompositeIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "comp.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b INTEGER, c TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	for i := 0; i < 2000; i++ {
		if err := tx.InsertRowid("t", int64(i+1), Null(), Int(int64(i%20)), Int(int64(i/20)), Text(fmt.Sprintf("v%04d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE INDEX ia ON t(a); CREATE INDEX iab ON t(a,b)"); err != nil {
		t.Fatal(err)
	}
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	q, err := parseSelect("SELECT id FROM t WHERE a=3 AND b=10")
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
	if plan.idx.Name != "iab" || len(plan.prefix) != 2 {
		t.Fatalf("chose %s prefix %d", plan.idx.Name, len(plan.prefix))
	}
	queries := []string{
		"SELECT id FROM t WHERE a=3 AND b=10 ORDER BY id",
		"SELECT id FROM t WHERE a=3 AND b>=10 AND b<15 ORDER BY b,id",
		"SELECT id FROM t WHERE a=3 ORDER BY b,id LIMIT 20",
		"SELECT id FROM t WHERE a>=18 AND b=10 ORDER BY a,b,id",
		"SELECT count(*) FROM t WHERE a=3 AND b=10",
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
