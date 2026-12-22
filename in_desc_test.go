package sqlite

import (
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// An equality, an IN list and an ORDER BY on the same indexed column: the values
// are visited from the largest and each prefix backwards, so no sorter. Sorting
// the result of a one-value list is unspecified for the ties on the key, so the
// rows are compared as a multiset.
func TestInListDescendingOrder(t *testing.T) {
	dir := t.TempDir()
	ourPath := filepath.Join(dir, "o.db")
	oraPath := filepath.Join(dir, "c.db")
	schema := "CREATE TABLE t(a INTEGER PRIMARY KEY, b INT); CREATE INDEX t_b ON t(b);"
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?)", i+1, i%5); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	runSQLite(t, oraPath, schema)
	runSQLite(t, oraPath, "BEGIN; INSERT INTO t SELECT value, (value-1)%5 FROM generate_series(1,40); COMMIT;")
	ours, err := Open(ourPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ours.Close()
	for _, q := range []string{
		"SELECT a FROM t WHERE b IN (1,2) ORDER BY b DESC",
		"SELECT a FROM t WHERE b IN (1,2) ORDER BY b",
		"SELECT a FROM t WHERE b IN (3) ORDER BY b DESC",
	} {
		got := strings.Split(strings.TrimSpace(rowsText(collect(t, mustQuery(t, ours, q)))), "\n")
		want := strings.Split(strings.TrimSpace(runSQLite(t, oraPath, q+";")), "\n")
		a := append([]string(nil), got...)
		b := append([]string(nil), want...)
		sort.Strings(a)
		sort.Strings(b)
		if strings.Join(a, ",") != strings.Join(b, ",") {
			t.Fatalf("%s: rows differ\n got %v\nwant %v", q, got, want)
		}
		if !strings.Contains(q, "IN (1,2)") {
			continue
		}
		// The key follows the requested direction.
		desc := strings.HasSuffix(strings.TrimSpace(q), "DESC")
		prev := 0
		for i, id := range got {
			n, _ := strconv.Atoi(id)
			key := (n - 1) % 5
			if i > 0 && (desc && key > prev || !desc && key < prev) {
				t.Fatalf("%s: key out of order at row %d (%v)", q, i, got)
			}
			prev = key
		}
		// The plan matches the C library's: the index, no sorter.
		if p := normQP(queryText(t, ours, "EXPLAIN QUERY PLAN "+q)); strings.Contains(p, "TEMP B-TREE") {
			t.Fatalf("%s: plan sorts: %q", q, p)
		}
	}
}

// The rowid alias is part of an index entry, so a query that reads only it is
// covered, as the C library reports.
func TestRowidAliasCovered(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "c.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT); CREATE INDEX t_b ON t(b)"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"SELECT a FROM t WHERE b = 'x'", "SELECT rowid FROM t WHERE b = 'x'"} {
		if p := queryText(t, db, "EXPLAIN QUERY PLAN "+q); !strings.Contains(p, "COVERING INDEX t_b") {
			t.Fatalf("%s: %q", q, p)
		}
	}
	// Reading another column keeps the table fetch.
	if p := queryText(t, db, "EXPLAIN QUERY PLAN SELECT c FROM t WHERE b = 'x'"); strings.Contains(p, "COVERING") {
		t.Fatalf("c should not be covered: %q", p)
	}
}
