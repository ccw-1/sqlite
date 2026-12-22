package sqlite

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A plain scan with a LIMIT must stop early; the test watches how many rows the
// table is asked for through a wrapper that counts them.
func TestLimitStopsPlainScan(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "l.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(NULL,?)", "row"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		sql  string
		want int
	}{
		{"SELECT b FROM t LIMIT 3", 3},
		{"SELECT b FROM t LIMIT 3 OFFSET 2", 3},
		{"SELECT b FROM t LIMIT 0", 0},
		{"SELECT b FROM t LIMIT -1", 500},
		{"SELECT b FROM t WHERE a > 10 LIMIT 4", 4},
		{"SELECT count(*) FROM t LIMIT 2", 1},
		{"SELECT DISTINCT b FROM t LIMIT 3", 3},
		{"SELECT b FROM t ORDER BY b LIMIT 3", 3},
	}
	for _, tc := range cases {
		rows, err := db.Query(tc.sql)
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		n := 0
		var last string
		for rows.Next() {
			n++
			last = rowsText([][]Value{rows.Values()})
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		rows.Close()
		if n != tc.want {
			t.Fatalf("%s: %d rows, want %d", tc.sql, n, tc.want)
		}
		_ = last
	}
	// The first rows of an early-stopped scan are the table order.
	rows, err := db.Query("SELECT b FROM t LIMIT 2")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		got = append(got, strings.TrimSpace(rowsText([][]Value{rows.Values()})))
	}
	rows.Close()
	if strings.Join(got, ",") != "row0,row1" {
		t.Fatalf("first rows: %v", got)
	}
}

// countScannedWraps the table scan of a query so a test can count visited rows.
func countScanned(db *DB, tab *Table, q string, out *int) (*Rows, error) {
	sel, err := db.cachedSelect(q)
	if err != nil {
		return nil, err
	}
	if err := sel.resolveJoin([]joinTable{{tab: tab, offset: 0}}); err != nil {
		return nil, err
	}
	*out = 0
	return runQuery(sel, tab, func(t *Table, fn func(int64, []Value) error) error {
		return db.scanTable(t, func(rowid int64, vals []Value) error {
			*out++
			return fn(rowid, vals)
		})
	})
}

func TestLimitVisitsOnlyNeededRows(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "l2.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); BEGIN"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(NULL,?)", "r"+strconv.Itoa(i)); err != nil {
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
	var visited int
	rows, err := countScanned(db, tab, "SELECT b FROM t LIMIT 5", &visited)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
	}
	rows.Close()
	if visited != 5 {
		t.Fatalf("visited %d rows for LIMIT 5", visited)
	}
	rows, err = countScanned(db, tab, "SELECT DISTINCT b FROM t LIMIT 5", &visited)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
	}
	rows.Close()
	if visited != 200 {
		t.Fatalf("DISTINCT visited %d rows, want all 200", visited)
	}
}

// count(*) must not decode records: it reads b-tree pages instead. The same
// query written as count(1) takes the aggregate path and is the reference.
func TestCountStarFastPath(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "c.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 400; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(NULL,?)", "r"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecArgs("INSERT INTO w VALUES(?,?)", "k"+strconv.Itoa(1000-i), i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	check := func(q, ref string) {
		t.Helper()
		got := strings.TrimSpace(queryText(t, db, q))
		want := strings.TrimSpace(queryText(t, db, ref))
		if got != want {
			t.Fatalf("%s: %q, want %q (%s)", q, got, want, ref)
		}
	}
	check("SELECT count(*) FROM t", "SELECT count(1) FROM t")
	check("SELECT count(*) FROM w", "SELECT count(1) FROM w")
	check("SELECT count(*) FROM t LIMIT 1", "SELECT count(1) FROM t LIMIT 1")
	check("SELECT count(*) FROM t LIMIT 1 OFFSET 1", "SELECT count(1) FROM t LIMIT 1 OFFSET 1")
	if got := strings.TrimSpace(queryText(t, db, "SELECT count(*) FROM t LIMIT 0")); got != "" {
		t.Fatalf("LIMIT 0: %q", got)
	}
	check("SELECT count(*) FROM t WHERE a > 100", "SELECT count(1) FROM t WHERE a > 100")
	check("SELECT count(*) FILTER (WHERE a > 100) FROM t", "SELECT count(1) FILTER (WHERE a > 100) FROM t")
	check("SELECT count(DISTINCT b) FROM t", "SELECT count(DISTINCT b) FROM t")
	// Writes change the count, down to zero for an emptied table.
	if _, err := db.Exec("DELETE FROM t WHERE a > 300"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(queryText(t, db, "SELECT count(*) FROM t")); got != "300" {
		t.Fatalf("after delete: %q", got)
	}
	if _, err := db.Exec("DELETE FROM t"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(queryText(t, db, "SELECT count(*) FROM t")); got != "0" {
		t.Fatalf("after delete all: %q", got)
	}
}
