package sqlite

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Values that do not fit a page are stored in overflow chains. Their cells, and
// the pages the chains occupy, have to survive inserts, updates that change the
// value's size, deletes and a VACUUM, and the file must still be one the C
// library reads.
func TestOverflowValuesModel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "o.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	value := func(id, size int) string {
		// A distinct prefix and length per row so a wrong chain shows up.
		head := fmt.Sprintf("%d:", id)
		return head + strings.Repeat(string(rune('a'+id%26)), size-len(head))
	}
	sizes := map[int]int{}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 80; i++ {
		n := 600 + i*13 // spans several overflow pages on a 512 byte page
		if _, err := st.Exec(i, value(i, n)); err != nil {
			t.Fatal(err)
		}
		sizes[i] = n
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		for id, n := range sizes {
			want := value(id, n)
			got := queryText(t, db, "SELECT b FROM t WHERE a = "+strconv.Itoa(id))
			if got != want && got != want+"\n" {
				t.Fatalf("%s: row %d is %d bytes, want %d (%q)", when, id, len(got), n, got[:minInt(len(got), 20)])
			}
			if got, want := queryText(t, db, "SELECT length(b) FROM t WHERE a = "+strconv.Itoa(id)), strconv.Itoa(n); got != want && got != want+"\n" {
				t.Fatalf("%s: length of row %d is %q, want %q", when, id, got, want)
			}
		}
		if got, want := queryText(t, db, "SELECT count(*), sum(length(b)) FROM t"), fmt.Sprintf("%d|%d", len(sizes), sumSizes(sizes)); got != want && got != want+"\n" {
			t.Fatalf("%s: count/sum %q, want %q", when, got, want)
		}
		if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
			t.Fatalf("%s: integrity %q", when, got)
		}
	}
	check("after insert")
	// The C library must accept the file and read the same lengths.
	cOut := runSQLite(t, path, "SELECT count(*), sum(length(b)) FROM t;\nPRAGMA integrity_check;\n")
	wantC := fmt.Sprintf("%d|%d\nok\n", len(sizes), sumSizes(sizes))
	if cOut != wantC {
		t.Fatalf("C library: %q, want %q", cOut, wantC)
	}
	// An update that makes a value much smaller frees overflow pages.
	if _, err := db.ExecArgs("UPDATE t SET b = ? WHERE a = ?", value(7, 20), 7); err != nil {
		t.Fatal(err)
	}
	sizes[7] = 20
	// An update that makes a value much larger allocates new ones.
	if _, err := db.ExecArgs("UPDATE t SET b = ? WHERE a = ?", value(9, 4000), 9); err != nil {
		t.Fatal(err)
	}
	sizes[9] = 4000
	check("after size changes")
	for id := 2; id <= 80; id += 2 {
		if _, err := db.Exec("DELETE FROM t WHERE a = " + strconv.Itoa(id)); err != nil {
			t.Fatal(err)
		}
		delete(sizes, id)
	}
	check("after deletes")
	// A VACUUM rewrites the file, overflow chains included.
	if err := db.Vacuum(); err != nil {
		t.Fatalf("vacuum: %v", err)
	}
	check("after vacuum")
	if cOut := runSQLite(t, path, "SELECT count(*), sum(length(b)) FROM t;\nPRAGMA integrity_check;\n"); cOut != fmt.Sprintf("%d|%d\nok\n", len(sizes), sumSizes(sizes)) {
		t.Fatalf("C library after vacuum: %q", cOut)
	}
}

func sumSizes(m map[int]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// A table grown one row per transaction splits and rebalances its pages as it
// goes, which is a different path from a bulk insert.
func TestManySmallTransactions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "s.db"), Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	rows := map[int]string{}
	for i := 1; i <= 250; i++ {
		v := "row-" + strconv.Itoa(i) + strings.Repeat("x", i%40)
		if _, err := db.ExecArgs("INSERT INTO t VALUES(?, ?)", i, v); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
		rows[i] = v
	}
	for id, want := range rows {
		if got := queryText(t, db, "SELECT b FROM t WHERE a = "+strconv.Itoa(id)); got != want && got != want+"\n" {
			t.Fatalf("row %d: %q, want %q", id, got, want)
		}
	}
	// Delete in the middle of the tree, one transaction at a time.
	for i := 200; i > 150; i-- {
		if _, err := db.Exec("DELETE FROM t WHERE a = " + strconv.Itoa(i)); err != nil {
			t.Fatalf("delete %d: %v", i, err)
		}
		delete(rows, i)
	}
	for id, want := range rows {
		if got := queryText(t, db, "SELECT b FROM t WHERE a = "+strconv.Itoa(id)); got != want && got != want+"\n" {
			t.Fatalf("after delete row %d: %q, want %q", id, got, want)
		}
	}
	if got, want := queryText(t, db, "SELECT count(*) FROM t"), strconv.Itoa(len(rows)); got != want && got != want+"\n" {
		t.Fatalf("count %q, want %q", got, want)
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
		t.Fatalf("integrity %q", got)
	}
}

// A partial index holds only the rows its predicate accepts, so an update that
// moves a row across the predicate must add or remove its entry.
func TestPartialIndexWrites(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "p.db"), Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, st := range []string{
		"CREATE TABLE t(a INTEGER PRIMARY KEY, n INT, s TEXT)",
		"CREATE INDEX t_pos ON t(n) WHERE n > 0",
		"CREATE UNIQUE INDEX t_s ON t(s)",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	const rows = 400
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t VALUES(?, ?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= rows; i++ {
		if _, err := st.Exec(i, i-200, "s"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Query the partial index with the hint, then move every row across the
	// predicate and back.
	// The model of the indexed column, so the predicate counts follow the writes.
	vals := map[int]int{}
	for i := 1; i <= rows; i++ {
		vals[i] = i - 200
	}
	countPositive := func() int {
		n := 0
		for _, v := range vals {
			if v > 0 {
				n++
			}
		}
		return n
	}
	check := func(when string) {
		t.Helper()
		if got, want := queryText(t, db, "SELECT count(*) FROM t WHERE n > 0"), strconv.Itoa(countPositive()); got != want && got != want+"\n" {
			t.Fatalf("%s: positive count %q, want %q", when, got, want)
		}
		if got, want := queryText(t, db, "SELECT count(*) FROM t INDEXED BY t_pos WHERE n > 0"), strconv.Itoa(countPositive()); got != want && got != want+"\n" {
			t.Fatalf("%s: hinted count %q, want %q", when, got, want)
		}
		if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
			t.Fatalf("%s: integrity %q", when, got)
		}
	}
	check("after insert")
	if _, err := db.Exec("UPDATE t SET n = -n WHERE a % 2 = 0"); err != nil {
		t.Fatal(err)
	}
	for i := 2; i <= rows; i += 2 {
		vals[i] = -vals[i]
	}
	check("after flipping signs")
	if _, err := db.Exec("UPDATE t SET n = 5 WHERE a % 7 = 0"); err != nil {
		t.Fatal(err)
	}
	for i := 7; i <= rows; i += 7 {
		vals[i] = 5
	}
	check("after moving rows into the predicate")
	if _, err := db.Exec("UPDATE t SET s = s || '!' WHERE a % 3 = 0"); err != nil {
		t.Fatal(err)
	}
	// a % 3 == 0 selects 133 of the 400 rows.
	if got := queryText(t, db, "SELECT count(*) FROM t WHERE s LIKE '%!'"); got != "133" && got != "133\n" {
		t.Fatalf("unique key rewrite: %q", got)
	}
	if _, err := db.Exec("DELETE FROM t WHERE a % 5 = 0"); err != nil {
		t.Fatal(err)
	}
	for i := 5; i <= rows; i += 5 {
		delete(vals, i)
	}
	check("after deletes")
}
