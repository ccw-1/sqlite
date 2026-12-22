package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestReturning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "returning.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES (1,'one'),(2,'two')"); err != nil {
		t.Fatal(err)
	}
	check := func(q, want string) {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := rowsText(collect(t, rows))
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Fatalf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	check("INSERT INTO t VALUES (3,'three') RETURNING id,b", "3|three")
	check("UPDATE t SET b='TWO' WHERE id=2 RETURNING *", "2|TWO")
	check("DELETE FROM t WHERE id=1 RETURNING id,b", "1|one")
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT id,b FROM t ORDER BY id;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2|TWO") || !strings.Contains(out, "3|three") {
		t.Fatalf("returning:\n%s", out)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query("INSERT INTO t VALUES (4,'four') RETURNING id")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() || rows.Values()[0].Int != 4 {
		t.Fatalf("tx returning: %v", rows.Values())
	}
	rows.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
