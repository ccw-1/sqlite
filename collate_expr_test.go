package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCollateExpressions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "collate.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a TEXT, b TEXT); INSERT INTO t VALUES ('B','x'),('a','y'),('C','z')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT 'a' = 'A', 'a' COLLATE NOCASE = 'A', 'a' COLLATE NOCASE = 'A' COLLATE BINARY",
		"SELECT a FROM t WHERE a COLLATE NOCASE = 'b'",
		"SELECT a FROM t WHERE a COLLATE BINARY = 'b'",
		"SELECT a FROM t ORDER BY a",
		"SELECT a FROM t ORDER BY a COLLATE NOCASE",
		"SELECT min(a), max(a) FROM t",
		"SELECT min(a COLLATE NOCASE), max(a COLLATE NOCASE) FROM t",
		"SELECT a, a IS DISTINCT FROM 'A' COLLATE NOCASE FROM t ORDER BY a",
		"SELECT 'x ' = 'x' COLLATE RTRIM, 'x ' COLLATE RTRIM = 'x'",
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

func TestColumnCollation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "collatecol.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a TEXT COLLATE NOCASE UNIQUE); INSERT INTO t VALUES ('B'),('a')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a FROM t WHERE a = 'b'",
		"SELECT a FROM t WHERE a = 'B'",
		"SELECT a FROM t ORDER BY a",
		"SELECT min(a), max(a) FROM t",
		"SELECT a FROM t WHERE a COLLATE BINARY = 'b'",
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
	if _, err := db.Exec("INSERT INTO t VALUES ('b')"); err == nil {
		t.Fatal("NOCASE unique duplicate accepted")
	}
}
