package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAutomaticJoinIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auto.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE big(a INT); CREATE TABLE small(a INT); INSERT INTO big VALUES (1),(2),(2),(3),(4),(4),(4)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO small VALUES (2),(4),(9)"); err != nil {
		t.Fatal(err)
	}
	q := "SELECT big.a FROM big JOIN small ON big.a=small.a ORDER BY big.a"
	rows, err := db.Query("EXPLAIN QUERY PLAN " + q)
	if err != nil {
		t.Fatal(err)
	}
	if plan := rowsText(collect(t, rows)); !strings.Contains(plan, "AUTOMATIC") {
		t.Fatalf("plan:\n%s", plan)
	}
	for _, sql := range []string{q, "SELECT small.a, big.a FROM small LEFT JOIN big ON small.a=big.a ORDER BY small.a, big.a"} {
		rows, err = db.Query(sql)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, sql+";"))
		if got != want {
			t.Fatalf("%s:\ngot:\n%s\nwant:\n%s", sql, got, want)
		}
	}
}

func TestAutomaticIndexPragma(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "autooff.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE a(x INT); CREATE TABLE b(x INT); INSERT INTO a VALUES (1),(2); INSERT INTO b VALUES (2),(3)"); err != nil {
		t.Fatal(err)
	}
	q := "EXPLAIN QUERY PLAN SELECT a.x FROM a JOIN b ON a.x=b.x"
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	if plan := rowsText(collect(t, rows)); !strings.Contains(plan, "AUTOMATIC") {
		t.Fatalf("default plan:\n%s", plan)
	}
	if _, err := db.Exec("PRAGMA automatic_index=OFF"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	if plan := rowsText(collect(t, rows)); strings.Contains(plan, "AUTOMATIC") {
		t.Fatalf("disabled plan:\n%s", plan)
	}
	rows, err = db.Query("SELECT a.x FROM a JOIN b ON a.x=b.x")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("rows = %q", got)
	}
}

func TestAutomaticJoinIndexFromWhere(t *testing.T) {
	path := filepath.Join(t.TempDir(), "autowhere.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		"CREATE TABLE a(x INT)",
		"CREATE TABLE b(x INT)",
		"CREATE TABLE c(x INT)",
		"INSERT INTO a VALUES (1),(2),(3)",
		"INSERT INTO b VALUES (2),(3),(4)",
		"INSERT INTO c VALUES (3),(4),(5)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	q := "SELECT a.x,b.x,c.x FROM a,b,c WHERE a.x=b.x AND a.x=c.x"
	rows, err := db.Query("EXPLAIN QUERY PLAN " + q)
	if err != nil {
		t.Fatal(err)
	}
	plan := rowsText(collect(t, rows))
	if !strings.Contains(plan, "AUTOMATIC") {
		t.Fatalf("plan:\n%s", plan)
	}
	rows, err = db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "3|3|3" {
		t.Fatalf("rows = %q", got)
	}
	if got := runSQLite(t, path, q+";\n"); got != "3|3|3\n" {
		t.Fatalf("C answered %q", got)
	}
}
