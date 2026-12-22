package sqlite

import (
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
)

// A delete that empties the last leaf under the root used to leave the root as an interior
// page with no cells, which the C library reads as corruption while this engine read the
// table back. The delete now pulls the child up.
func TestDeleteCollapsesEmptyRoot(t *testing.T) {
	for _, pageSize := range []int{1024, 4096} {
		for _, leaveRows := range []int{20, 2, 0} {
			name := fmt.Sprintf("page%d-keep%d", pageSize, leaveRows)
			t.Run(name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "d.db")
				db, err := Create(path, Options{PageSize: pageSize})
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
				tx, err := db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				for i := 1; i <= 200; i++ {
					if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?)", int64(i), "value "+strconv.Itoa(i)); err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				// One statement deletes everything above the rows to keep, which empties
				// leaves and eventually the interior pages above them.
				if _, err := db.Exec(fmt.Sprintf("DELETE FROM t WHERE a > %d", leaveRows)); err != nil {
					t.Fatal(err)
				}
				want := strconv.Itoa(leaveRows)
				if got := trimRows(queryText(t, db, "SELECT count(*) FROM t")); got != want {
					t.Fatalf("engine count = %q, want %d", got, leaveRows)
				}
				if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM t;"); got != "ok\n"+want+"\n" {
					t.Fatalf("C answered %q, want ok and %s rows", got, want)
				}
				// The table stays writable and the new rows are visible to both engines.
				for i := 1000; i < 1010; i++ {
					if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?)", int64(i), "new "+strconv.Itoa(i)); err != nil {
						t.Fatal(err)
					}
				}
				if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM t;"); got != "ok\n"+strconv.Itoa(leaveRows+10)+"\n" {
					t.Fatalf("after inserts C answered %q", got)
				}
				if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
					t.Fatalf("engine integrity_check: %s", got)
				}
			})
		}
	}
}

// Every row of a table can go, and the file stays readable by both engines.
func TestDeleteAllRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "all.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "CREATE INDEX tb ON t(b)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 500; i++ {
		if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?)", int64(i), "v"+strconv.Itoa(i%7)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t"); err != nil {
		t.Fatal(err)
	}
	if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM t;"); got != "ok\n0\n" {
		t.Fatalf("C answered %q", got)
	}
	// And the table works again afterwards.
	mustExecT(t, db, "INSERT INTO t VALUES(1,'back')")
	if got := runSQLite(t, path, "SELECT b FROM t WHERE b = 'back';"); got != "back\n" {
		t.Fatalf("C read %q", got)
	}
}
