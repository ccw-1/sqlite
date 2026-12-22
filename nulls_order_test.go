package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestOrderNulls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nulls.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT); INSERT INTO t VALUES (2,1),(NULL,2),(1,3),(NULL,4)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT b,a FROM t ORDER BY a, b",
		"SELECT b,a FROM t ORDER BY a DESC, b",
		"SELECT b,a FROM t ORDER BY a ASC NULLS LAST, b",
		"SELECT b,a FROM t ORDER BY a DESC NULLS FIRST, b",
		"SELECT b,a FROM t ORDER BY a ASC NULLS FIRST, b",
		"SELECT b,a FROM t ORDER BY a DESC NULLS LAST, b",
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
	if _, err := db.Exec("CREATE INDEX ia ON t(a)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT b,a FROM t ORDER BY a ASC NULLS LAST, b")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	want := runSQLite(t, path, "SELECT b,a FROM t ORDER BY a ASC NULLS LAST, b;")
	if strings.TrimSpace(got) != strings.TrimSpace(want) {
		t.Fatalf("indexed nulls order:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
