package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestHashAggregateAndQuery(t *testing.T) {
	if !oracleAtLeast(t, 3, 54) {
		t.Skip("oracle lacks sha3_agg")
	}
	path := filepath.Join(t.TempDir(), "hq.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a); INSERT INTO t VALUES ('a'),('ab'),(x'010203'),(NULL),(1),(1.5)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		`SELECT hex(sha3_agg(a)) FROM t`,
		`SELECT hex(sha3_agg(a ORDER BY rowid)) FROM t`,
		`SELECT hex(sha3_agg(a,224)), hex(sha3_agg(a,384)), hex(sha3_agg(a,512)) FROM t`,
		`SELECT hex(sha3_query('select 1'))`,
		`SELECT hex(sha3_query('select 1;'))`,
		`SELECT quote(sha1_query('select 1'))`,
		`SELECT hex(sha3_query('select 1',224)), hex(sha3_query('select 1',384)), hex(sha3_query('select 1',512))`,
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
