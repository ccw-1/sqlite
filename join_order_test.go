package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCommaJoinUsesStatOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jo.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE big(a INT); CREATE TABLE small(a INT); CREATE INDEX ib ON big(a); CREATE INDEX ism ON small(a)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := tx.ExecArgs("INSERT INTO big VALUES (?)", i%10); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		if _, err := tx.ExecArgs("INSERT INTO small VALUES (?)", i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	q := "SELECT count(*) FROM big, small WHERE big.a=small.a"
	rows, err := db.Query("EXPLAIN QUERY PLAN " + q)
	if err != nil {
		t.Fatal(err)
	}
	plan := rowsText(collect(t, rows))
	if !strings.Contains(plan, "SCAN small") || strings.Index(plan, "SCAN small") > strings.Index(plan, "SEARCH big") {
		t.Fatalf("plan did not put small first:\n%s", plan)
	}
	// The WHERE equality drives a probe of the inner index.
	if !strings.Contains(plan, "SEARCH big USING COVERING INDEX ib") {
		t.Fatalf("plan did not probe big through ib:\n%s", plan)
	}
	rows, err = db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := strings.TrimSpace(runSQLite(t, path, q+";"))
	if got != want {
		t.Fatalf("count: got %s want %s", got, want)
	}
}
