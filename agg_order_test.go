package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAggregateOrderBy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aggorder.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, v TEXT, k INT); INSERT INTO t VALUES (1,'b',2),(1,'a',3),(1,'c',1),(2,'x',2),(2,'y',1)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT group_concat(v ORDER BY k) FROM t",
		"SELECT group_concat(v, '-' ORDER BY k DESC) FROM t",
		"SELECT g, group_concat(v ORDER BY k) FROM t GROUP BY g ORDER BY g",
		"SELECT string_agg(v, '|' ORDER BY k DESC) FROM t",
		"SELECT group_concat(v ORDER BY k DESC, v ASC) FROM t",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}

func TestAggregateOrderBySpill(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "aggorderspill.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetGroupSpillGroups(2)
	if _, err := db.Exec("CREATE TABLE t(g INT, v TEXT, k INT); INSERT INTO t VALUES (1,'b',2),(1,'a',3),(1,'c',1),(2,'x',2),(2,'y',1)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT g, group_concat(v ORDER BY k) FROM t GROUP BY g ORDER BY g")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := "1|c,b,a\n2|y,x"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
