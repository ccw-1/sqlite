package sqlite

import (
	"encoding/binary"
	"path/filepath"
	"strings"
	"testing"
)

// TestRTreeCheckAgreesWithC validates an r-tree this engine wrote with rtreecheck
// and with the C library, and validates a file the C library wrote.
func TestRTreeCheckAgreesWithC(t *testing.T) {
	dir := t.TempDir()
	ours := filepath.Join(dir, "ours.db")
	db, err := Create(ours, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE VIRTUAL TABLE r USING rtree(id, x1, x2, y1, y2)")
	mustExecT(t, db, "CREATE VIRTUAL TABLE ri USING rtree_i32(id, a, b)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 300; i++ {
		if _, err := tx.ExecArgs("INSERT INTO r VALUES(?,?,?,?,?)", int64(i),
			float64(i), float64(i)+1, float64(i*2), float64(i*2)+1); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecArgs("INSERT INTO ri VALUES(?,?,?)", int64(i), int64(-i), int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"SELECT rtreecheck('r')", "SELECT rtreecheck('ri')"} {
		if got := trimRows(queryText(t, db, q)); got != "ok" {
			t.Errorf("%s = %q", q, got)
		}
	}
	db.Close()
	if got := runSQLite(t, ours, "SELECT rtreecheck('r');\nSELECT rtreecheck('ri');\nPRAGMA integrity_check;"); got != "ok\nok\nok\n" {
		t.Fatalf("C answered %q", got)
	}
	// A file the C library wrote reads and checks the same way here.
	theirs := filepath.Join(dir, "theirs.db")
	runSQLite(t, theirs, "CREATE VIRTUAL TABLE r USING rtree(id, x1, x2);\n")
	runSQLite(t, theirs, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<200) INSERT INTO r SELECT x, x, x+5 FROM c;\n")
	cDB, err := Open(theirs)
	if err != nil {
		t.Fatal(err)
	}
	defer cDB.Close()
	if got := trimRows(queryText(t, cDB, "SELECT rtreecheck('r')")); got != "ok" {
		t.Errorf("checking a C file: %q", got)
	}
}

// TestRTreeCheckFindsProblems requires a description when the index and the rowid
// shadow table disagree, which is what a missing or duplicated entry looks like.
func TestRTreeCheckFindsProblems(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE VIRTUAL TABLE r USING rtree(id, x1, x2)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 40; i++ {
		if _, err := tx.ExecArgs("INSERT INTO r VALUES(?,?,?)", int64(i), float64(i), float64(i)+1); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Delete a row from the rowid shadow table behind the engine's back.
	rowidTab, err := db.Table("r_rowid")
	if err != nil {
		t.Fatal(err)
	}
	tx2, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var victim int64 = -1
	if err := tx2.scanRows(rowidTab, func(rowid int64, vals []Value) error {
		if victim < 0 {
			victim = rowid
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if victim < 0 {
		t.Fatal("no rowid rows")
	}
	if err := tx2.deleteRowInternal("r_rowid", victim, true); err != nil {
		t.Fatal(err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	got := trimRows(queryText(t, db, "SELECT rtreecheck('r')"))
	if got == "ok" {
		t.Fatalf("a missing rowid row was not reported")
	}
	if !strings.Contains(got, "rowid") {
		t.Errorf("the report does not name the problem: %q", got)
	}
}

// TestRTreeCheckRefusesNonRTree requires an error for a table that is not an r-tree
// and for a name that does not exist.
func TestRTreeCheckRefusesNonRTree(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "nr.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a)")
	if _, err := db.Query("SELECT rtreecheck('t')"); err == nil {
		t.Errorf("rtreecheck on an ordinary table was accepted")
	}
	if _, err := db.Query("SELECT rtreecheck('nope')"); err == nil {
		t.Errorf("rtreecheck on a missing table was accepted")
	}
}

// TestRTreeLeavesNoOrphanNodes walks the node table and requires every node to be
// reachable from the root. The C library's rtreecheck does not look for orphans, so
// a split that abandoned a node used to leave one behind unnoticed: growing the
// tree above the root dropped the half node's row from the maps but never deleted
// it.
func TestRTreeLeavesNoOrphanNodes(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "orph.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE VIRTUAL TABLE r USING rtree(id, x1, x2)")
	// Enough rows to grow the tree above the root several times.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 1200; i++ {
		if _, err := tx.ExecArgs("INSERT INTO r VALUES(?,?,?)", int64(i), float64(i), float64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// And a delete, which removes nodes too.
	if _, err := db.Exec("DELETE FROM r WHERE id % 3 = 0"); err != nil {
		t.Fatal(err)
	}
	reachable, total := rtreeNodeReach(t, db, "r")
	if total == 0 {
		t.Fatal("no nodes")
	}
	if reachable != total {
		t.Fatalf("%d of %d nodes are reachable from the root", reachable, total)
	}
	if got := trimRows(queryText(t, db, "SELECT rtreecheck('r')")); got != "ok" {
		t.Fatalf("rtreecheck = %q", got)
	}
}

// rtreeNodeReach counts the nodes reachable from the root and the nodes present.
func rtreeNodeReach(t *testing.T, db *DB, name string) (reachable, total int) {
	t.Helper()
	rows, err := db.Query("SELECT nodeno, data FROM " + quoteIdent(name+"_node") + " ORDER BY nodeno")
	if err != nil {
		t.Fatal(err)
	}
	blobs := map[int64][]byte{}
	for rows.Next() {
		v := rows.Values()
		blobs[v[0].Int] = append([]byte(nil), v[1].Bytes...)
	}
	rows.Close()
	total = len(blobs)
	root, ok := blobs[1]
	if !ok {
		t.Fatal("no root node")
	}
	if len(root) < 4 {
		t.Fatal("root node is truncated")
	}
	depth := int(int16(uint16(root[0])<<8 | uint16(root[1])))
	seen := map[int64]bool{}
	var walk func(id int64, level int)
	walk = func(id int64, level int) {
		if seen[id] {
			return
		}
		seen[id] = true
		blob, ok := blobs[id]
		if !ok || len(blob) < 4 {
			return
		}
		n := int(uint16(blob[2])<<8 | uint16(blob[3]))
		cell := 8 + 8*(depth*0) // cell size does not matter for the rowids below
		for i := 0; i < n; i++ {
			_ = cell
			off := 4 + i*(8+8) // id plus two 4-byte coordinates
			if off+8 > len(blob) {
				return
			}
			child := int64(binary.BigEndian.Uint64(blob[off : off+8]))
			if level > 0 {
				walk(child, level-1)
			}
		}
	}
	walk(1, depth)
	return len(seen), total
}

// TestRTreeDMLWithSubquery requires a subquery in the WHERE of an r-tree DELETE or
// UPDATE to work. The r-tree statement is dispatched before the ordinary DML path
// expands subqueries, so the token parser saw the parenthesised SELECT and answered
// "expected )".
func TestRTreeDMLWithSubquery(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "rsq.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE VIRTUAL TABLE r USING rtree(id, x1, x2)")
	mustExecT(t, db, "INSERT INTO r VALUES(1,0,1),(2,2,3),(3,4,5)")
	mustExecT(t, db, "DELETE FROM r WHERE id = (SELECT min(id) FROM r)")
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM r")); got != "2" {
		t.Fatalf("after the delete: %q rows", got)
	}
	mustExecT(t, db, "UPDATE r SET x1 = 9 WHERE id = (SELECT max(id) FROM r)")
	// The r-tree normalises a box whose minimum is past its maximum, as C does.
	if got := trimRows(queryText(t, db, "SELECT x1, x2 FROM r WHERE id = 3")); got != "5.0|9.0" {
		t.Fatalf("after the update: %q", got)
	}
	// And the same inside an explicit transaction.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("DELETE FROM r WHERE id IN (SELECT id FROM r WHERE x2 > 8)"); err != nil {
		t.Fatalf("delete in a transaction: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM r")); got != "1" {
		t.Fatalf("after the transaction: %q rows", got)
	}
	if got := trimRows(queryText(t, db, "SELECT rtreecheck('r')")); got != "ok" {
		t.Fatalf("rtreecheck = %q", got)
	}
}
