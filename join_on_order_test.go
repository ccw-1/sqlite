package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestExplicitJoinUsesStatOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jo2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE big(a INT, b INT); CREATE INDEX ib ON big(a); CREATE TABLE small(a INT, b INT); CREATE INDEX ism ON small(a)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := tx.ExecArgs("INSERT INTO big VALUES (?,?)", i%20, i); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		if _, err := tx.ExecArgs("INSERT INTO small VALUES (?,?)", i, i*10); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	q := "SELECT big.b, small.b FROM big JOIN small ON big.a=small.a WHERE big.b>=0 ORDER BY big.b, small.b"
	rows, err := db.Query("EXPLAIN QUERY PLAN " + q)
	if err != nil {
		t.Fatal(err)
	}
	plan := rowsText(collect(t, rows))
	if strings.Index(plan, "SCAN small") < 0 || strings.Index(plan, "SCAN small") > strings.Index(plan, "big") {
		t.Fatalf("plan did not put small first:\n%s", plan)
	}
	rows, err = db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := strings.TrimSpace(runSQLite(t, path, q+";"))
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
