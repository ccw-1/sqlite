package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// The C shell's bytecode and sqlite_stmt extensions are available as table
// functions here; the opcodes of bytecode are this engine's own, not VDBE
// bytecode.
func TestBytecodeAndStmtModules(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "m.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INT, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'x')")
	st, err := db.Prepare("SELECT a, b FROM t WHERE a=?")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.Query(1)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
	}
	rows.Close()
	// The prepared and executed statement is listed.
	list := queryText(t, db, "SELECT ncol, ro, type FROM sqlite_stmt WHERE sql LIKE 'SELECT a, b FROM t%'")
	if list != "2|1|1" {
		t.Fatalf("sqlite_stmt row: %q", list)
	}
	r, err := db.Query("SELECT * FROM sqlite_stmt LIMIT 0")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.Columns(), ", "); got != "sql, ncol, ro, type" {
		t.Fatalf("sqlite_stmt columns: %q", got)
	}
	r.Close()
	// An INSERT prepared through ExecArgs is classified as an insert.
	if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?)", 2, "y"); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT type, ro FROM sqlite_stmt WHERE sql LIKE 'INSERT INTO t%'"); got != "2|0" {
		t.Fatalf("insert row: %q", got)
	}
	// bytecode returns the EXPLAIN rows for the statement.
	r, err = db.Query("SELECT * FROM bytecode('SELECT a FROM t WHERE a=1')")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.Columns(), ","); got != "addr,opcode,p1,p2,p3,p4,p5,comment" {
		t.Fatalf("bytecode columns: %q", got)
	}
	n := 0
	for r.Next() {
		n++
	}
	r.Close()
	if n == 0 {
		t.Fatal("bytecode returned no rows")
	}
	if _, err := db.Query("SELECT * FROM bytecode('NOT SQL')"); err == nil {
		t.Fatal("bytecode accepted invalid SQL")
	}
	// The module list names both, and everything else that is implemented.
	mods := queryText(t, db, "PRAGMA module_list")
	for _, want := range []string{"bytecode", "sqlite_stmt", "fsdir", "tables_used", "fts5", "rtree", "json_each", "generate_series", "zipfile"} {
		if !strings.Contains(mods, want) {
			t.Errorf("module_list lacks %q: %q", want, mods)
		}
	}
}
