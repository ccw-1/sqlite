package sqlite

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// longKey builds a key of the given length that starts with id, so a wrong
// overflow chain shows up as a wrong prefix.
func longKey(id, size int) string {
	head := fmt.Sprintf("k%04d:", id)
	return head + strings.Repeat(string(rune('A'+id%26)), size-len(head))
}

// A WITHOUT ROWID table stores its rows in the primary key b-tree, so a long key
// spills into overflow pages there. The file must still be one the C library
// reads.
func TestWithoutRowidOverflowKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "w.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID"); err != nil {
		t.Fatal(err)
	}
	const rows = 60
	const keyLen = 800
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO w VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < rows; i++ {
		if _, err := st.Exec(longKey(i, keyLen), i); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < rows; i += 7 {
		want := strconv.Itoa(i)
		if got := queryText(t, db, "SELECT v FROM w WHERE k = '"+longKey(i, keyLen)+"'"); got != want && got != want+"\n" {
			t.Fatalf("key %d: %q, want %q", i, got, want)
		}
	}
	// A key range in key order.
	lo, hi := longKey(10, keyLen), longKey(20, keyLen)
	if got, want := queryText(t, db, "SELECT count(*) FROM w WHERE k BETWEEN '"+lo+"' AND '"+hi+"'"), "11"; got != want && got != want+"\n" {
		t.Fatalf("key range: %q, want %q", got, want)
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
		t.Fatalf("integrity: %q", got)
	}
	// The C library reads the same rows from the same file.
	cOut := runSQLite(t, path, "SELECT count(*), sum(v) FROM w;\n"+
		"SELECT v FROM w WHERE k = '"+longKey(7, keyLen)+"';\nPRAGMA integrity_check;\n")
	sum := 0
	for i := 0; i < rows; i++ {
		sum += i
	}
	wantC := fmt.Sprintf("%d|%d\n7\nok\n", rows, sum)
	if cOut != wantC {
		t.Fatalf("C library: %q, want %q", cOut, wantC)
	}
}

// A delete that empties an index leaf is left for the rebuild at commit, so the
// empty leaf never reaches the file. The C library must read the result.
func TestWithoutRowidDeleteLeavesNoEmptyLeaf(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "w.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO w VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60; i++ {
		if _, err := st.Exec(longKey(i, 200), i); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecArgs("DELETE FROM w WHERE k = ?", longKey(5, 200)); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT count(*) FROM w"); got != "59" && got != "59\n" {
		t.Fatalf("count after delete: %q", got)
	}
	if got := runSQLite(t, path, "PRAGMA integrity_check;"); got != "ok\n" {
		t.Fatalf("the C library rejects the file: %q", got)
	}
}

// A secondary index entry can also spill: the key is the indexed value plus the
// rowid.
func TestIndexOverflowKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "i.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, st := range []string{
		"CREATE TABLE t(a INTEGER PRIMARY KEY, s TEXT)",
		"CREATE INDEX t_s ON t(s)",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	const rows = 50
	const valLen = 700
	vals := map[int]string{}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= rows; i++ {
		v := longKey(i, valLen)
		if _, err := st.Exec(i, v); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
		vals[i] = v
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// An exact lookup through the index.
	for i := 1; i <= rows; i += 9 {
		if got, want := queryText(t, db, "SELECT a FROM t WHERE s = '"+vals[i]+"'"), strconv.Itoa(i); got != want && got != want+"\n" {
			t.Fatalf("index lookup %d: %q, want %q", i, got, want)
		}
	}
	// A range and an ordered scan through the index.
	keys := make([]string, 0, len(vals))
	for _, v := range vals {
		keys = append(keys, v)
	}
	sort.Strings(keys)
	if got, want := queryText(t, db, "SELECT count(*) FROM t WHERE s >= '"+keys[10]+"' AND s < '"+keys[20]+"'"), "10"; got != want && got != want+"\n" {
		t.Fatalf("index range: %q, want %q", got, want)
	}
	if got, want := queryText(t, db, "SELECT COUNT(*) FROM (SELECT a FROM t ORDER BY s LIMIT 5)"), "5"; got != want {
		t.Fatalf("ordered scan: %q", got)
	}
	// Update the indexed value (the entry moves) and delete a row.
	if _, err := db.ExecArgs("UPDATE t SET s = ? WHERE a = ?", longKey(500, valLen), 4); err != nil {
		t.Fatal(err)
	}
	vals[4] = longKey(500, valLen)
	if got := queryText(t, db, "SELECT a FROM t WHERE s = '"+vals[4]+"'"); got != "4" && got != "4\n" {
		t.Fatalf("after index update: %q", got)
	}
	if _, err := db.Exec("DELETE FROM t WHERE a = 6"); err != nil {
		t.Fatal(err)
	}
	delete(vals, 6)
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
		t.Fatalf("integrity: %q", got)
	}
	if cOut := runSQLite(t, path, "SELECT count(*) FROM t;\nPRAGMA integrity_check;\n"); cOut != "49\nok\n" {
		t.Fatalf("C library: %q", cOut)
	}
}

// Triggers write through the same b-tree paths, from inside another statement.
func TestTriggersOnBigTables(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "t.db"), Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, st := range []string{
		"CREATE TABLE t(a INTEGER PRIMARY KEY, v TEXT)",
		"CREATE TABLE log(id INTEGER PRIMARY KEY, what TEXT, val TEXT)",
		"CREATE TRIGGER t_ai AFTER INSERT ON t BEGIN INSERT INTO log(what, val) VALUES('i', NEW.v); END",
		"CREATE TRIGGER t_ad AFTER DELETE ON t BEGIN INSERT INTO log(what, val) VALUES('d', OLD.v); END",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	const rows = 300
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= rows; i++ {
		if _, err := st.Exec(i, "v"+strconv.Itoa(i)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got, want := queryText(t, db, "SELECT count(*) FROM log"), strconv.Itoa(rows); got != want && got != want+"\n" {
		t.Fatalf("log after insert: %q, want %q", got, want)
	}
	// The log is a second table with its own leaves; check a few entries.
	for _, id := range []int{1, 150, rows} {
		if got, want := queryText(t, db, "SELECT val FROM log WHERE id = "+strconv.Itoa(id)), "v"+strconv.Itoa(id); got != want && got != want+"\n" {
			t.Fatalf("log row %d: %q, want %q", id, got, want)
		}
	}
	for i := 1; i <= rows; i += 3 {
		if _, err := db.Exec("DELETE FROM t WHERE a = " + strconv.Itoa(i)); err != nil {
			t.Fatalf("delete %d: %v", i, err)
		}
	}
	deleted := (rows + 2) / 3
	if got, want := queryText(t, db, "SELECT count(*) FROM log"), strconv.Itoa(rows+deleted); got != want && got != want+"\n" {
		t.Fatalf("log after delete: %q, want %q", got, want)
	}
	if got, want := queryText(t, db, "SELECT count(*) FROM t"), strconv.Itoa(rows-deleted); got != want && got != want+"\n" {
		t.Fatalf("rows after delete: %q, want %q", got, want)
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
		t.Fatalf("integrity: %q", got)
	}
}

// A savepoint has to undo page changes, including splits that happened after it.
func TestSavepointRollbackOfPageChanges(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "s.db"), Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatal(err)
	}
	// The transaction is run through SQL so the savepoint sees the same pages.
	mustExec := func(stmts ...string) {
		t.Helper()
		for _, st := range stmts {
			if _, err := db.Exec(st); err != nil {
				t.Fatalf("%s: %v", st, err)
			}
		}
	}
	mustExec("BEGIN")
	for i := 1; i <= 100; i++ {
		mustExec("INSERT INTO t VALUES(" + strconv.Itoa(i) + ", 'v" + strconv.Itoa(i) + "')")
	}
	mustExec("COMMIT")
	mustExec("BEGIN", "SAVEPOINT sp")
	for i := 101; i <= 400; i++ {
		mustExec("INSERT INTO t VALUES(" + strconv.Itoa(i) + ", 'v" + strconv.Itoa(i) + "')")
	}
	mustExec("DELETE FROM t WHERE a <= 50")
	mustExec("ROLLBACK TO sp", "RELEASE sp", "COMMIT")
	// The table is exactly as it was before the savepoint.
	if got, want := queryText(t, db, "SELECT count(*), sum(a) FROM t"), "100|5050"; got != want && got != want+"\n" {
		t.Fatalf("after rollback: %q, want %q", got, want)
	}
	for _, id := range []int{1, 50, 51, 100} {
		if got, want := queryText(t, db, "SELECT v FROM t WHERE a = "+strconv.Itoa(id)), "v"+strconv.Itoa(id); got != want && got != want+"\n" {
			t.Fatalf("row %d: %q, want %q", id, got, want)
		}
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
		t.Fatalf("integrity: %q", got)
	}
}

// Deleting every row of a WITHOUT ROWID table, one transaction at a time, must
// leave a file the C library reads at every step: each delete that would empty a
// leaf is left to the rebuild at commit.
func TestWithoutRowidDeleteEveryRow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "w.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO w VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	const rows = 200
	for i := 0; i < rows; i++ {
		if _, err := st.Exec(fmt.Sprintf("key%04d", i), i); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Delete in an order that opens a gap in the middle of the tree first, then
	// walks the rest.
	order := make([]int, 0, rows)
	for i := rows / 2; i < rows; i++ {
		order = append(order, i)
	}
	for i := 0; i < rows/2; i++ {
		order = append(order, i)
	}
	for n, i := range order {
		if _, err := db.ExecArgs("DELETE FROM w WHERE k = ?", fmt.Sprintf("key%04d", i)); err != nil {
			t.Fatalf("delete %d: %v", i, err)
		}
		if n%40 == 39 {
			want := fmt.Sprintf("%d\nok\n", rows-n-1)
			if got := runSQLite(t, path, "SELECT count(*) FROM w;\nPRAGMA integrity_check;\n"); got != want {
				t.Fatalf("after %d deletes the C library answered %q, want %q", n+1, got, want)
			}
		}
	}
	if got := runSQLite(t, path, "SELECT count(*) FROM w;\nPRAGMA integrity_check;\n"); got != "0\nok\n" {
		t.Fatalf("after every delete: %q", got)
	}
}
