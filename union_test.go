package sqlite

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestUnionAndUnionAll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "union.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); CREATE TABLE u(a INT); INSERT INTO t VALUES (1),(2); INSERT INTO u VALUES (2),(3)"); err != nil {
		t.Fatal(err)
	}
	check := func(q, want string) {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		lines := strings.Split(strings.TrimSpace(rowsText(collect(t, rows))), "\n")
		sort.Strings(lines)
		got := strings.Join(lines, "\n")
		if got != want {
			t.Fatalf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	check("SELECT a FROM t UNION SELECT a FROM u", "1\n2\n3")
	check("SELECT a FROM t UNION ALL SELECT a FROM u", "1\n2\n2\n3")
	if _, err := db.Query("SELECT a FROM t UNION SELECT a,a FROM u"); err == nil {
		t.Fatal("union column count mismatch accepted")
	}
	// A UNION inside a derived table goes through the subquery path.
	rows, err := db.Query("SELECT count(*) FROM (SELECT a FROM t UNION SELECT a FROM u) AS x")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() || rows.Values()[0].Int != 3 {
		t.Fatalf("derived union: %v", rows.Values())
	}
	rows.Close()
}
