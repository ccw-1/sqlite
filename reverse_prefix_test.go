package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// A reverse scan of an index prefix: the cursor seeks past the prefix and walks
// back, so a descending order over an equality prefix needs no sorter.
func TestReversePrefixScan(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "r.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b INT, c INT); CREATE INDEX t_b ON t(b); CREATE INDEX t_bc ON t(b, c); BEGIN"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?,?)", i+1, i%4, i%3); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a FROM t WHERE b = 2 ORDER BY a DESC",
		"SELECT a FROM t WHERE b = 2 AND c = 1 ORDER BY a DESC",
		"SELECT a FROM t WHERE b = 2 ORDER BY b DESC",
		"SELECT a FROM t WHERE b = 2 AND c IN (0,1) ORDER BY c DESC",
		"SELECT a FROM t WHERE b = 2 ORDER BY c DESC",
		"SELECT a FROM t WHERE b IN (1,2) ORDER BY b DESC",
	}
	for _, qtxt := range queries {
		q, err := parseSelect(qtxt)
		if err != nil {
			t.Fatalf("%s: %v", qtxt, err)
		}
		if err := q.resolve(tab); err != nil {
			t.Fatalf("%s: %v", qtxt, err)
		}
		plan, err := db.chooseIndex(q, tab)
		if err != nil {
			t.Fatalf("%s: %v", qtxt, err)
		}
		if plan != nil && plan.reverse {
			// A reverse seek is a single-key probe per value; a range cannot use
			// it, and a plain prefix seek needs the prefix to pin the whole index
			// key so the remaining order is the rowid.
			if plan.rangeCol >= 0 && plan.lo != nil {
				t.Fatalf("%s: reverse plan with a range bound", qtxt)
			}
			if len(plan.points) == 0 && len(plan.prefix) > 0 && len(plan.prefix) != len(plan.idx.cols) {
				t.Fatalf("%s: reverse prefix plan with %d of %d prefix columns",
					qtxt, len(plan.prefix), len(plan.idx.cols))
			}
		}
	}
	// Every shape returns what the C library returns, planned or sorted.
	for _, q := range []string{
		"SELECT a FROM t WHERE b = 2 ORDER BY a DESC",
		"SELECT a FROM t WHERE b = 2 AND c = 1 ORDER BY a DESC",
		"SELECT a FROM t WHERE b = 2 ORDER BY a DESC LIMIT 5",
		"SELECT a FROM t WHERE b = 2 ORDER BY c DESC, a DESC",
		"SELECT a FROM t WHERE b IN (1,2) ORDER BY b DESC, a",
	} {
		got := strings.TrimSpace(rowsText(collect(t, mustQuery(t, db, q))))
		want := strings.TrimSpace(runSQLite(t, db.path, q+";"))
		if got != want {
			t.Fatalf("%s:\n got %q\nwant %q", q, got, want)
		}
	}
}
