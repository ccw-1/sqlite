package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestRowidProbeJoinOrderWithoutStats checks the no-statistics rowid join
// preference: the C library drives the non-rowid relation and probes the rowid
// relation, and repeated outer keys must still find the same row.
func TestRowidProbeJoinOrderWithoutStats(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "j.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := "CREATE TABLE t(a INTEGER PRIMARY KEY, b INT);" +
		"CREATE TABLE u(x INT, t_a INT);" +
		"CREATE INDEX ut ON u(t_a);" +
		"INSERT INTO t VALUES(1,10),(2,20),(3,30);" +
		"INSERT INTO u VALUES(100,1),(101,1),(102,2),(103,3);"
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	ora := filepath.Join(dir, "c.db")
	runSQLite(t, ora, setup)
	for _, q := range []string{
		"SELECT t.a, u.x FROM t JOIN u ON u.t_a=t.a ORDER BY t.a, u.x",
		"SELECT t.a, u.x FROM t, u WHERE u.t_a=t.a ORDER BY t.a, u.x",
		"SELECT count(*), sum(u.x) FROM t JOIN u ON u.t_a=t.a",
	} {
		got := strings.TrimSpace(queryText(t, db, q))
		want := strings.TrimSpace(runSQLite(t, ora, q+";"))
		if got != want {
			t.Errorf("%s:\n got %q\nwant %q", q, got, want)
		}
	}
}

// TestSeekRowidRepeated checks that seeking the same rowid twice in a row does
// not skip to the next row after the first Next.
func TestSeekRowidRepeated(t *testing.T) {
	db := joinFixture(t)
	defer db.Close()
	tab, err := db.Table("a")
	if err != nil {
		t.Fatal(err)
	}
	cur, err := db.NewTableCursor(tab.RootPage)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := cur.SeekRowid(1); err != nil {
			t.Fatal(err)
		}
		rid, _, err := cur.Next()
		if err != nil {
			t.Fatal(err)
		}
		if rid != 1 {
			t.Fatalf("seek %d returned rowid %d, want 1", i, rid)
		}
	}
}
