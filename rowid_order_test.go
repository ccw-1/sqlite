package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestRowidOrderAndEdges(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "ro.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	// Enough rows for interior pages, so the reverse table walk crosses them.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 500; i++ {
		if _, err := tx.Exec(fmt.Sprintf("INSERT INTO t VALUES(%d,'v%d')", i, i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Both directions of rowid order come from the scan, with no sorter.
	for _, sql := range []string{
		"SELECT a FROM t ORDER BY a",
		"SELECT a FROM t ORDER BY a DESC",
		"SELECT a FROM t ORDER BY rowid DESC",
		"SELECT a FROM t ORDER BY oid DESC",
	} {
		plan := queryText(t, db, "EXPLAIN QUERY PLAN "+sql)
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s: plan sorts: %q", sql, plan)
		}
	}
	if got := queryText(t, db, "SELECT a FROM t ORDER BY a DESC LIMIT 3"); got != "500\n499\n498" {
		t.Fatalf("descending limit: %q", got)
	}
	if got := queryText(t, db, "SELECT a FROM t ORDER BY rowid DESC LIMIT 2 OFFSET 1"); got != "499\n498" {
		t.Fatalf("descending offset: %q", got)
	}
	// A bounded scan stays forward and still honours the range.
	if got := queryText(t, db, "SELECT a FROM t WHERE a>497 ORDER BY a"); got != "498\n499\n500" {
		t.Fatalf("range with ascending order: %q", got)
	}
	// A bounded range also runs backwards, so no sorter is used either.
	if got := queryText(t, db, "SELECT a FROM t WHERE a>497 ORDER BY a DESC"); got != "500\n499\n498" {
		t.Fatalf("range with descending order: %q", got)
	}
	if plan := queryText(t, db, "EXPLAIN QUERY PLAN SELECT a FROM t WHERE a BETWEEN 10 AND 20 ORDER BY a DESC"); strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("descending range sorts: %q", plan)
	}
	if got := queryText(t, db, "SELECT a FROM t WHERE a BETWEEN 10 AND 13 ORDER BY a DESC"); got != "13\n12\n11\n10" {
		t.Fatalf("bounded descending rows: %q", got)
	}
	// The rowid edges need no scan.
	if got := queryText(t, db, "SELECT min(a) FROM t"); got != "1" {
		t.Fatalf("min rowid: %q", got)
	}
	if got := queryText(t, db, "SELECT max(a) FROM t"); got != "500" {
		t.Fatalf("max rowid: %q", got)
	}
	if plan := queryText(t, db, "EXPLAIN QUERY PLAN SELECT max(a) FROM t"); strings.Contains(plan, "SCAN") {
		t.Fatalf("max rowid scans: %q", plan)
	}
	// A descending order over a non rowid column still sorts.
	if plan := queryText(t, db, "EXPLAIN QUERY PLAN SELECT b FROM t ORDER BY b DESC"); !strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("non indexed order did not sort: %q", plan)
	}
}
