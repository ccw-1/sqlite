package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCollationInGroupingAndPredicates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "collgrp.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a TEXT); INSERT INTO t VALUES ('A'),('a'),('B'),('b ')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT DISTINCT a COLLATE NOCASE FROM t ORDER BY 1",
		"SELECT DISTINCT a COLLATE RTRIM FROM t ORDER BY 1",
		"SELECT a COLLATE NOCASE, count(*) FROM t GROUP BY a COLLATE NOCASE ORDER BY 1",
		"SELECT a COLLATE RTRIM, count(*) FROM t GROUP BY a COLLATE RTRIM ORDER BY 1",
		"SELECT count(*) FROM t WHERE a COLLATE NOCASE IN ('a','b')",
		"SELECT count(*) FROM t WHERE a COLLATE NOCASE NOT IN ('a')",
		"SELECT count(*) FROM t WHERE a COLLATE NOCASE BETWEEN 'A' AND 'B'",
		"SELECT count(*) FROM t WHERE a COLLATE RTRIM = 'b'",
		"SELECT a FROM t ORDER BY 1 DESC",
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
