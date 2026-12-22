package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestColumnNamePragmas(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "names.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT); INSERT INTO t VALUES (1,2)"); err != nil {
		t.Fatal(err)
	}
	cols := func(q string) string {
		t.Helper()
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(rows.Columns(), ",")
	}
	if got := cols("SELECT a, b AS x, t.a FROM t"); got != "a,x,a" {
		t.Fatalf("default %q", got)
	}
	if _, err := db.Exec("PRAGMA full_column_names=ON"); err != nil {
		t.Fatal(err)
	}
	if got := cols("SELECT a, b AS x, t.a FROM t"); got != "t.a,x,t.a" {
		t.Fatalf("full %q", got)
	}
	if _, err := db.Exec("PRAGMA full_column_names=OFF"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA short_column_names=OFF"); err != nil {
		t.Fatal(err)
	}
	if got := cols("SELECT a, b AS x, t.a FROM t"); got != "a,x,t.a" {
		t.Fatalf("short off %q", got)
	}
}
