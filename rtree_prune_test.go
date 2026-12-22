package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func rtreePruneDB(t *testing.T) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "r.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExecT(t, db, "CREATE VIRTUAL TABLE r USING rtree(id, x1, x2, y1, y2)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	// A 40 by 20 grid of unit boxes, enough for interior nodes.
	for i := 0; i < 800; i++ {
		x := float64(i % 40)
		y := float64(i / 40)
		if _, err := tx.Exec(fmt.Sprintf("INSERT INTO r VALUES(%d,%f,%f,%f,%f)", i+1, x, x+1, y, y+1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func TestRTreeSpatialPruning(t *testing.T) {
	db, path := rtreePruneDB(t)
	for _, q := range []string{
		"SELECT id FROM r WHERE x1<=2 AND x2>=1 AND y1<=2 AND y2>=1 ORDER BY id",
		"SELECT id FROM r WHERE x1<=5 AND x1>=5 ORDER BY id",
		"SELECT id FROM r WHERE x2>=39 ORDER BY id LIMIT 5",
		"SELECT count(*) FROM r WHERE y1<=1 AND y2>=0",
		"SELECT count(*) FROM r",
	} {
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		got := strings.TrimSpace(queryText(t, db, q))
		if got != want {
			t.Errorf("%s:\n got %q\nwant %q", q, got, want)
		}
	}
	// A box query visits a fraction of the nodes; a predicate on the id does
	// not prune at all.
	queryText(t, db, "SELECT id FROM r WHERE x1<=2 AND x2>=1 AND y1<=2 AND y2>=1")
	if !db.rtreePrune.pruned {
		t.Fatal("the box query did not prune")
	}
	total := 0
	if err := db.scanTable(func() *Table {
		tab, err := db.tableLookup(rtreeNodeShadowName("r"))
		if err != nil {
			t.Fatal(err)
		}
		return tab
	}(), func(int64, []Value) error {
		total++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if db.rtreePrune.visited >= total {
		t.Fatalf("visited %d of %d nodes", db.rtreePrune.visited, total)
	}
	// Only visited nodes are read: the skipped parts of the tree stay on disk.
	if db.rtreePrune.loaded > db.rtreePrune.visited {
		t.Fatalf("loaded %d nodes for %d visited", db.rtreePrune.loaded, db.rtreePrune.visited)
	}
	if db.rtreePrune.loaded >= total {
		t.Fatalf("read %d of %d nodes for a narrow query", db.rtreePrune.loaded, total)
	}
	queryText(t, db, "SELECT count(*) FROM r WHERE id > 5")
	if db.rtreePrune.pruned {
		t.Fatal("a rowid predicate pruned the tree")
	}
	// The pruned walk returns every row the box query needs.
	rows := strings.Split(strings.TrimSpace(queryText(t, db, "SELECT id FROM r WHERE x1<=2 AND x2>=1 AND y1<=2 AND y2>=1")), "\n")
	if len(rows) == 0 {
		t.Fatal("the box query returned nothing")
	}
}
