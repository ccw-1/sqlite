package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCoveringIndexScan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cover.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT, c TEXT); CREATE INDEX ib ON t(b); INSERT INTO t VALUES (1,10,'x'),(2,20,'y'),(3,30,'z')"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sql   string
		cover bool
	}{
		{"SELECT b FROM t WHERE b>=20 ORDER BY b", true},
		// A grouped query is covered when every column it reads is in the
		// index: the grouping phase then never visits the table.
		{"SELECT b,count(*) FROM t WHERE b>=20 GROUP BY b", true},
		{"SELECT a FROM t WHERE b=20", false},
		{"SELECT * FROM t WHERE b=20", false},
	} {
		q, err := parseSelect(tc.sql)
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
		if plan == nil || plan.cover != tc.cover {
			t.Errorf("%s: cover=%v want %v", tc.sql, plan != nil && plan.cover, tc.cover)
		}
	}
	for _, sql := range []string{
		"SELECT b FROM t WHERE b>=20 ORDER BY b",
		"SELECT b FROM t WHERE b=20",
		"SELECT * FROM t WHERE b=20",
		"SELECT a FROM t WHERE b=20",
	} {
		rows, err := db.Query(sql)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, sql+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", sql, got, want)
		}
	}
}
