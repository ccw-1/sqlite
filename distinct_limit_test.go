package sqlite

import (
	"path/filepath"
	"testing"
)

// A LIMIT must not bound the sort of a DISTINCT query: the sort runs before the
// duplicates are removed, so keeping only limit+offset rows there returns too few
// rows. Both pushdowns (the bounded sort in the scan and the row-order heap) had
// the bug.
func TestDistinctLimitAfterSort(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "d.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := "CREATE TABLE t(a INTEGER PRIMARY KEY, b INT, c INT); CREATE INDEX rb ON t(b);" +
		"INSERT INTO t VALUES(1,0,5),(2,1,6),(3,2,7),(4,2,8),(5,NULL,9),(6,3,10),(7,3,11),(8,3,12)"
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	ora := filepath.Join(dir, "c.db")
	runSQLite(t, ora, setup)
	for _, q := range []string{
		"SELECT DISTINCT b FROM t ORDER BY b LIMIT 5",
		"SELECT DISTINCT b FROM t ORDER BY 1 LIMIT 5",
		"SELECT DISTINCT b FROM t ORDER BY b LIMIT 2",
		"SELECT DISTINCT b FROM t ORDER BY b LIMIT 100",
		"SELECT DISTINCT b FROM t ORDER BY b DESC LIMIT 5",
		"SELECT DISTINCT b FROM t ORDER BY b DESC LIMIT 3 OFFSET 1",
		"SELECT DISTINCT b FROM t ORDER BY b LIMIT 3 OFFSET 2",
		"SELECT DISTINCT b FROM t NOT INDEXED ORDER BY b LIMIT 5",
		"SELECT DISTINCT b FROM t NOT INDEXED ORDER BY b DESC LIMIT 5",
		"SELECT DISTINCT b, c FROM t ORDER BY b, c LIMIT 4",
		"SELECT DISTINCT b FROM t LIMIT 5",
		"SELECT DISTINCT b FROM t ORDER BY b NULLS FIRST LIMIT 5",
		"SELECT DISTINCT b FROM t ORDER BY b NULLS LAST LIMIT 5",
	} {
		got := rowsTextSQLite(collect(t, mustQuery(t, db, q)))
		want := runSQLite(t, ora, q+";")
		if got != want {
			t.Errorf("%s:\n got %q\nwant %q", q, got, want)
		}
	}
}
