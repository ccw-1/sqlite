package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUserCollation(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "uc.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RegisterCollation("mycase", func(a, b string) int {
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	}); err != nil {
		t.Fatal(err)
	}
	defer db.UnregisterCollation("mycase")
	if _, err := db.Exec("CREATE TABLE t(a TEXT COLLATE mycase, b INT); CREATE INDEX ia ON t(a); INSERT INTO t VALUES ('A',1),('a',2),('B',3)"); err != nil {
		t.Fatal(err)
	}
	queries := []struct{ q, want string }{
		{"SELECT count(*) FROM t WHERE a='A'", "2"},
		{"SELECT a,sum(b) FROM t GROUP BY a ORDER BY a", "A|3\nB|3"},
		{"SELECT a FROM t ORDER BY a", "A\na\nB"},
		{"SELECT name FROM pragma_collation_list() WHERE name='mycase'", "mycase"},
	}
	for _, tc := range queries {
		rows, err := db.Query(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.q, got, tc.want)
		}
	}
	if _, err := db.Exec("CREATE UNIQUE INDEX ua ON t(a)"); err == nil {
		t.Fatal("unique custom collation index accepted duplicates")
	}
}
