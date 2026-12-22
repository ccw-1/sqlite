package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func explainDetails(t *testing.T, db *DB, q string) []string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	if got := strings.Join(rows.Columns(), ","); got != "id,parent,notused,detail" {
		t.Fatalf("columns %q", got)
	}
	var out []string
	for rows.Next() {
		v := rows.Values()
		out = append(out, v[3].Text(EncUTF8))
	}
	return out
}

func TestExplainQueryPlan(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eqp.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); CREATE INDEX ia ON t(a); CREATE INDEX ib ON t(b); CREATE TABLE u(a INT, c TEXT); CREATE INDEX iu ON u(a)"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		q    string
		want string
	}{
		{"EXPLAIN QUERY PLAN SELECT * FROM t WHERE a = 1", "SEARCH t USING INDEX ia"},
		{"EXPLAIN QUERY PLAN SELECT * FROM t WHERE b = 'x'", "SEARCH t USING INDEX ib"},
		{"EXPLAIN QUERY PLAN SELECT * FROM t", "SCAN t"},
		{"EXPLAIN QUERY PLAN SELECT * FROM t JOIN u ON u.a = t.a", "SEARCH u USING INDEX"},
		{"EXPLAIN QUERY PLAN SELECT a, count(*) FROM t GROUP BY a ORDER BY a", "USING COVERING INDEX ia"},
		{"EXPLAIN QUERY PLAN SELECT DISTINCT a FROM t", "USING COVERING INDEX ia"},
		{"EXPLAIN QUERY PLAN SELECT * FROM t ORDER BY b", "USING INDEX ib"},
		{"EXPLAIN QUERY PLAN SELECT 1", "SCAN CONSTANT ROW"},
	}
	for _, c := range cases {
		got := strings.Join(explainDetails(t, db, c.q), "\n")
		if !strings.Contains(got, c.want) {
			t.Errorf("%s:\n%s\nwant substring %q", c.q, got, c.want)
		}
	}
	if rows, err := db.Query("EXPLAIN SELECT * FROM t"); err != nil {
		t.Fatal(err)
	} else if got := strings.Join(rows.Columns(), ","); got != "addr,opcode,p1,p2,p3,p4,p5,comment" {
		t.Fatalf("plain EXPLAIN columns %q", got)
	}
}
