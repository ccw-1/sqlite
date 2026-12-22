package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJoinOrderUsesFilterEstimate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jf.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE big(a INT, b INT); CREATE TABLE small(a INT); CREATE INDEX ib ON big(b); CREATE INDEX ism ON small(a)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if _, err := tx.ExecArgs("INSERT INTO big VALUES (?, ?)", i, i); err != nil {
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
	q := "SELECT count(*) FROM big JOIN small ON big.a=small.a WHERE big.b=3"
	rows, err := db.Query("EXPLAIN QUERY PLAN " + q)
	if err != nil {
		t.Fatal(err)
	}
	plan := rowsText(collect(t, rows))
	if strings.Index(plan, "big") > strings.Index(plan, "small") {
		t.Fatalf("filtered table was not chosen first:\n%s", plan)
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

func TestOuterJoinPrefixReorders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jo2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE big(a INT); CREATE TABLE small(a INT); CREATE TABLE l(a INT); CREATE INDEX ib ON big(a); CREATE INDEX ism ON small(a); CREATE INDEX il ON l(a)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if _, err := tx.ExecArgs("INSERT INTO big VALUES (?)", i); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		if _, err := tx.ExecArgs("INSERT INTO small VALUES (?)", i); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecArgs("INSERT INTO l VALUES (?)", i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	q := "SELECT count(*) FROM big JOIN small ON big.a=small.a LEFT JOIN l ON l.a=small.a"
	rows, err := db.Query("EXPLAIN QUERY PLAN " + q)
	if err != nil {
		t.Fatal(err)
	}
	plan := rowsText(collect(t, rows))
	if strings.Index(plan, "small") > strings.Index(plan, "big") {
		t.Fatalf("outer-join inner prefix was not reordered:\n%s", plan)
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
