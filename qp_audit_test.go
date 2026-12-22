package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// EXPLAIN QUERY PLAN must describe the same plan the C library picks for a
// battery of queries over an indexed schema. The shell decorates the rows with a
// tree, so only the detail column is compared.
func TestQueryPlanAudit(t *testing.T) {
	schema := `CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b TEXT, c INT);
CREATE INDEX t_a ON t(a);
CREATE INDEX t_b ON t(b);
CREATE UNIQUE INDEX t_ab ON t(a,b);
CREATE INDEX t_c ON t(c) WHERE a > 0;
CREATE TABLE u(k INTEGER PRIMARY KEY, v TEXT);
CREATE INDEX u_v ON u(v);`
	queries := []string{
		"SELECT * FROM t",
		"SELECT * FROM t WHERE id = 5",
		"SELECT * FROM t WHERE a = 5",
		"SELECT * FROM t WHERE a > 5",
		"SELECT * FROM t WHERE a > 5 AND a < 20",
		"SELECT * FROM t WHERE a IN (1,2,3)",
		"SELECT * FROM t WHERE a = 1 AND b = 'x'",
		"SELECT * FROM t WHERE b = 'x' ORDER BY a",
		"SELECT * FROM t ORDER BY a",
		"SELECT * FROM t ORDER BY a DESC",
		"SELECT * FROM t ORDER BY b, a",
		"SELECT count(*), a FROM t GROUP BY a",
		"SELECT DISTINCT b FROM t",
		"SELECT * FROM t JOIN u ON u.k = t.id",
		"SELECT * FROM t JOIN u ON u.v = t.b",
		"SELECT * FROM t WHERE a = 1 AND c = 2",
		"SELECT * FROM t WHERE c = 2 AND a > 0",
		"SELECT * FROM t WHERE a IS NULL",
		"SELECT * FROM t WHERE b LIKE 'abc%'",
		// An equality pins the column, so the order needs no sorter; the rowid
		// is also free once the prefix covers the whole index key.
		"SELECT * FROM t WHERE a = 5 ORDER BY a",
		"SELECT * FROM t WHERE a = 5 ORDER BY a DESC",
		"SELECT * FROM t WHERE a = 5 ORDER BY id",
		"SELECT * FROM t WHERE a = 5 ORDER BY c",
		"SELECT * FROM t WHERE a = 5 AND b = 'x' ORDER BY b DESC",
	}
	dir := t.TempDir()
	ourPath := filepath.Join(dir, "o.db")
	oraPath := filepath.Join(dir, "c.db")
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("ours: %v", err)
	}
	db.Close()
	runSQLite(t, oraPath, schema)
	ours, err := Open(ourPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ours.Close()
	for _, q := range queries {
		a := normQP(queryText(t, ours, "EXPLAIN QUERY PLAN "+q))
		b := normQP(runSQLite(t, oraPath, "EXPLAIN QUERY PLAN "+q+";"))
		if a != b {
			t.Errorf("%s\n ours: %q\n C:    %q", q, a, b)
		}
	}
}

func normQP(s string) string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if i := strings.Index(line, "|"); i >= 0 {
			line = line[i+1:]
			if j := strings.LastIndex(line, "|"); j >= 0 {
				line = line[j+1:]
			}
		}
		line = strings.TrimSpace(line)
		line = strings.TrimLeft(line, "`|-`")
		line = strings.TrimSpace(line)
		if line == "" || line == "QUERY PLAN" {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, " / ")
}
