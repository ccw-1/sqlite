package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestIndexedByHints(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ib.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT); CREATE INDEX ia ON t(a); CREATE INDEX ib ON t(b); INSERT INTO t VALUES (1,2),(2,1)"); err != nil {
		t.Fatal(err)
	}
	checkPlan := func(q, want string) {
		t.Helper()
		rows, err := db.Query("EXPLAIN QUERY PLAN " + q)
		if err != nil {
			t.Fatal(err)
		}
		text := rowsText(collect(t, rows))
		if !strings.Contains(text, want) {
			t.Fatalf("%s plan:\n%s\nwant %s", q, text, want)
		}
	}
	checkPlan("SELECT * FROM t INDEXED BY ia WHERE a=1", "ia")
	checkPlan("SELECT * FROM t NOT INDEXED WHERE a=1", "SCAN t")
	rows, err := db.Query("SELECT a FROM t INDEXED BY ia WHERE a=1")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1" {
		t.Fatalf("result %q", got)
	}
	if _, err := db.Query("SELECT * FROM t INDEXED BY nope WHERE a=1"); err == nil {
		t.Fatal("unknown INDEXED BY accepted")
	}
	for _, q := range []string{
		"SELECT count(*) FROM t INDEXED BY nope WHERE a=1",
		"SELECT b, count(*) FROM t INDEXED BY nope GROUP BY b",
		"SELECT DISTINCT b FROM t INDEXED BY nope",
	} {
		if _, err := db.Query(q); err == nil {
			t.Fatalf("unknown INDEXED BY accepted: %s", q)
		}
	}
	for _, q := range []string{
		"SELECT count(*) FROM t INDEXED BY ia WHERE a=1",
		"SELECT count(*) FROM t NOT INDEXED WHERE a=1",
	} {
		rows, err = db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1" {
			t.Fatalf("%s = %q", q, got)
		}
	}
}
