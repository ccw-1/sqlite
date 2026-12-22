package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestGroupConcat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gc.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, v TEXT); INSERT INTO t VALUES (1,'a'),(1,NULL),(1,'b'),(2,'x'),(2,'y')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT group_concat(v) FROM t",
		"SELECT g, group_concat(v) FROM t GROUP BY g ORDER BY g",
		"SELECT group_concat(v, '-') FROM t",
		"SELECT group_concat(v, NULL) FROM t",
		"SELECT string_agg(v, '|') FROM t",
		"SELECT group_concat(CAST(g AS TEXT), ':') FROM t",
		"SELECT group_concat(v) FROM t WHERE v IS NULL",
		"SELECT group_concat(v, '-') OVER () FROM t",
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

func TestGroupConcatSpill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gcspill.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetGroupSpillGroups(2)
	if _, err := db.Exec("CREATE TABLE t(g INT, v TEXT); INSERT INTO t VALUES (1,'a'),(1,'b'),(1,'c'),(2,'x')"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT g, group_concat(v, '-') FROM t GROUP BY g ORDER BY g")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := "1|a-b-c\n2|x"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
