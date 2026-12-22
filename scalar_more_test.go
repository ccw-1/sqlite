package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMoreScalarFunctions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "funcs2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT round(2.5), round(1.234,2), sign(-2.5), ceil(1.2), floor(1.8), trunc(1.9) FROM t LIMIT 1",
		"SELECT octet_length('é'), concat('a',NULL,'b'), concat_ws('-', 'a', NULL, 'b') FROM t LIMIT 1",
		"SELECT hex(unhex('4142')), length(zeroblob(4)), length(randomblob(5)) FROM t LIMIT 1",
		"SELECT printf('%d %s %.1f', 1, 'x', 2.5), format('%x', 255) FROM t LIMIT 1",
		"SELECT typeof(random()) FROM t LIMIT 1",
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
