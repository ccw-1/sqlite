package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDistinctAggregates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aggdistinct.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, v INT, s TEXT); INSERT INTO t VALUES (1,1,'a'),(1,2,'b'),(1,2,'b'),(1,NULL,'c'),(2,3,'a'),(2,3,'a')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT count(DISTINCT v), sum(DISTINCT v), avg(DISTINCT v), min(DISTINCT v), max(DISTINCT v), total(DISTINCT v) FROM t",
		"SELECT count(ALL v), sum(ALL v) FROM t",
		"SELECT g, count(DISTINCT v), group_concat(DISTINCT s) FROM t GROUP BY g ORDER BY g",
		"SELECT group_concat(DISTINCT s) FROM t",
		"SELECT count(DISTINCT v) FILTER (WHERE g = 1) FROM t",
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
	for _, q := range []string{
		"SELECT count(DISTINCT *) FROM t",
		"SELECT sum(DISTINCT v) OVER () FROM t",
	} {
		if _, err := db.Query(q); err == nil {
			t.Fatalf("%s: expected error", q)
		}
	}
}

func TestDistinctAggregateSpill(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "aggdistinctspill.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetGroupSpillGroups(2)
	if _, err := db.Exec("CREATE TABLE t(g INT, v TEXT); INSERT INTO t VALUES (1,'a'),(1,'b'),(1,'a'),(2,'x'),(2,'x')"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT g, group_concat(DISTINCT v) FROM t GROUP BY g ORDER BY g")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := "1|a,b\n2|x"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
