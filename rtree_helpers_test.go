package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestRTreeHelpersAgreeWithC requires rtreenode() and rtreedepth() to answer exactly what the
// C library answers. Both take a node blob, not a table name: the C library's rtreenode('rt',
// 1) returns nothing and rtreedepth('rt') raises "Invalid argument to rtreedepth()", which
// this engine reproduces.
func TestRTreeHelpersAgreeWithC(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rh.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE VIRTUAL TABLE rt USING rtree(id, x1, x2, y1, y2)")
	mustExecT(t, db, "INSERT INTO rt VALUES(1,0,1,0,1),(2,2.5,3.25,2,3),(3,-1.5,0.5,-2.5,-1.25)")
	queries := []string{
		"SELECT nodeno, rtreedepth(data) FROM rt_node ORDER BY nodeno",
		"SELECT nodeno, rtreenode(2, data) FROM rt_node ORDER BY nodeno",
		"SELECT rtreenode(2, 'x')",
		"SELECT rtreenode(0, data), rtreenode(6, data) FROM rt_node",
	}
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		if got != want {
			t.Errorf("%s:\nours:\n%s\nC:\n%s", q, got, want)
		}
	}
	// A value that is not a blob raises the C library's error.
	if _, err := db.Query("SELECT rtreedepth('x')"); err == nil {
		t.Fatalf("rtreedepth on text was accepted")
	} else if !strings.Contains(err.Error(), "Invalid argument to rtreedepth()") {
		t.Fatalf("rtreedepth error = %v", err)
	}
	// A tree with an interior node reports its depth from the root blob.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 4; i <= 400; i++ {
		if _, err := tx.ExecArgs("INSERT INTO rt VALUES(?,?,?,?,?)", int64(i),
			float64(i), float64(i)+1, float64(i), float64(i)+1); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(runSQLite(t, path, "SELECT rtreedepth(data) FROM rt_node WHERE nodeno=1;"))
	got := strings.TrimSpace(rowsText(collect(t, mustQuery(t, db, "SELECT rtreedepth(data) FROM rt_node WHERE nodeno=1"))))
	if got != want || got == "0" {
		t.Fatalf("root depth = %q, C says %q", got, want)
	}
}

// TestRTreeHelpersListed requires function_list to name both helpers with their arity.
func TestRTreeHelpersListed(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "rl.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := trimRows(queryText(t, db,
		"SELECT name, narg FROM pragma_function_list WHERE name IN ('rtreenode','rtreedepth') ORDER BY name")); got != "rtreedepth|1\nrtreenode|2" {
		t.Fatalf("function_list = %q", got)
	}
}

// TestSQLiteOffsetFallback requires sqlite_offset of something that is not a column of a table
// b-tree to be NULL, as the C library's OP_Offset answers, rather than a sentinel integer.
func TestSQLiteOffsetFallback(t *testing.T) {
	if !oracleHasFunction(t, "sqlite_offset(1)") {
		// sqlite_offset() is compiled out of a build without SQLITE_ENABLE_OFFSET_SQL_FUNC,
		// which is the oracle on some hosts.
		t.Skip("the sqlite3 CLI has no sqlite_offset()")
	}
	path := filepath.Join(t.TempDir(), "so.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a)")
	mustExecT(t, db, "INSERT INTO t VALUES(1),(2)")
	for _, q := range []string{"SELECT sqlite_offset(1)", "SELECT typeof(sqlite_offset(1))", "SELECT sqlite_offset('x')"} {
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsTextSQLite(collect(t, rows)))
		if got != want {
			t.Errorf("%s: ours %q, C %q", q, got, want)
		}
	}
	// A real column still reports the offset of the row's record, and agrees with C.
	want := strings.TrimSpace(runSQLite(t, path, "SELECT sqlite_offset(a) FROM t ORDER BY a;"))
	got := strings.TrimSpace(rowsTextSQLite(collect(t, mustQuery(t, db, "SELECT sqlite_offset(a) FROM t ORDER BY a"))))
	if got != want {
		t.Errorf("offsets: ours %q, C %q", got, want)
	}
}
