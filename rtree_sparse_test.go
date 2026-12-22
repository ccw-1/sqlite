package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// A delete can leave an r-tree leaf well below its capacity. The C library
// accepts such a tree: its rtreecheck and integrity_check pass, so leaving the
// leaf sparse (rather than reinserting its entries) is a space trade off, not a
// compatibility problem.
func TestRTreeSparseLeavesAreAccepted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "r.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	mustExecT(t, db, "CREATE VIRTUAL TABLE r USING rtree(id, x1, x2, y1, y2)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 400; i++ {
		x := float64(i % 20)
		y := float64(i / 20)
		if _, err := tx.Exec(fmt.Sprintf("INSERT INTO r VALUES(%d,%f,%f,%f,%f)", i+1, x, x+0.1, y, y+0.1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// One transaction, not 380: the property under test is the shape of the tree the deletes
	// leave behind, and 380 separate commits cost nine seconds for the same page states.
	dtx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 380; i++ {
		if _, err := dtx.Exec(fmt.Sprintf("DELETE FROM r WHERE id=%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := dtx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT count(*) FROM r"); got != "20" {
		t.Fatalf("rows left: %q", got)
	}
	db.Close()
	_ = prepareDBFile(path)
	out := strings.TrimSpace(runSQLite(t, path, "SELECT rtreecheck('r');\nPRAGMA integrity_check;"))
	if out != "ok\nok" {
		t.Fatalf("C checks: %q", out)
	}
}
