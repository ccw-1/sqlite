package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCommonScalarFunctions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "funcs.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); INSERT INTO t VALUES (1,'abcdef'),(2,NULL)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT coalesce(NULL,'x'), ifnull(NULL,2), nullif(1,2), iif(1,'y','n'), typeof(1.5) FROM t LIMIT 1",
		"SELECT substr('abcdef',2,3), substr('abcdef',-2), instr('abcdef','cd'), replace('a-b-c','-','+') FROM t LIMIT 1",
		"SELECT trim('  x  '), ltrim('  x  '), rtrim('  x  '), hex('abc'), quote('a'), char(65,66), unicode('AB') FROM t LIMIT 1",
		"SELECT a, coalesce(b,'none'), length(b), substr(b,2,2) FROM t ORDER BY a",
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
}

func TestSelectWithoutFrom(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nofrom.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		"SELECT 1, 'x', 1+2",
		"SELECT coalesce(NULL,'x'), substr('abcdef',2,3), typeof(1.5)",
		"SELECT 1 WHERE 0",
		"SELECT 1 WHERE 1",
	} {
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
}
