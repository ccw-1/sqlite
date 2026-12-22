package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func expressionIndexFixture(t *testing.T) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "exprplan.db")
	runSQLite(t, path, `
CREATE TABLE t(id INTEGER PRIMARY KEY, b TEXT, c INTEGER);
CREATE INDEX ie ON t(lower(b));
CREATE INDEX iu ON t(b) WHERE c > 0;
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		b := fmt.Sprintf("%c%03d", byte('A'+i%26), i)
		if err := tx.InsertRowid("t", int64(i+1), Null(), Text(b), Int(int64(i%7))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func TestExpressionAndPartialIndexPlans(t *testing.T) {
	db, path := expressionIndexFixture(t)
	defer db.Close()
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		sql  string
		idx  string
		plan bool
	}{
		{"SELECT id FROM t WHERE lower(b) = 'a000'", "ie", true},
		{"SELECT id FROM t WHERE lower(b) >= 'm000'", "ie", true},
		{"SELECT id FROM t ORDER BY lower(b)", "ie", true},
		{"SELECT id FROM t WHERE b = 'A000' AND c > 3", "iu", true},
		{"SELECT id FROM t WHERE b = 'A000'", "", false},
	}
	for _, c := range cases {
		q, err := parseSelect(c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		if err := q.resolve(tab); err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		plan, err := db.chooseIndex(q, tab)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		if c.plan {
			if plan == nil || plan.idx == nil || plan.idx.Name != c.idx {
				t.Fatalf("%s: plan %+v, want %s", c.sql, plan, c.idx)
			}
		} else if plan != nil && plan.idx != nil && plan.idx.Name == "iu" {
			t.Fatalf("%s: used partial index without its predicate", c.sql)
		}
	}
	queries := []string{
		"SELECT id,b FROM t WHERE lower(b) = 'a000'",
		"SELECT id,b FROM t WHERE lower(b) >= 'm000' AND lower(b) < 'n000' ORDER BY lower(b), id",
		"SELECT id,b FROM t ORDER BY lower(b), id LIMIT 20",
		"SELECT id,b FROM t WHERE b = 'A000' AND c > 3 ORDER BY id",
		"SELECT id,b FROM t WHERE b = 'A000' ORDER BY id",
	}
	for _, sql := range queries {
		rows, err := db.Query(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		got := rowsText(collect(t, rows))
		want := runSQLite(t, path, sql+"\n")
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", sql, got, want)
		}
	}
}
