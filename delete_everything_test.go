package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

// Emptying every kind of table and index leaves a file both engines read, and everything works
// again afterwards: this is where the empty-page and empty-root paths meet.
func TestDeleteEverythingThenReuse(t *testing.T) {
	t.Parallel()
	for _, pageSize := range []int{1024, 4096} {
		path := filepath.Join(t.TempDir(), "all"+strconv.Itoa(pageSize)+".db")
		db, err := Create(path, Options{PageSize: pageSize})
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)`,
			`CREATE INDEX tb ON t(b)`,
			`CREATE UNIQUE INDEX tc ON t(c) WHERE c IS NOT NULL`,
			`CREATE INDEX texpr ON t(lower(b))`,
			`CREATE TABLE wr(k TEXT, n INT, PRIMARY KEY (k, n)) WITHOUT ROWID`,
			`CREATE INDEX wrn ON wr(n)`,
			`CREATE TABLE wr2(k TEXT PRIMARY KEY, v TEXT) WITHOUT ROWID`,
		} {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 300; i++ {
			if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?,?)", int64(i), "b"+strconv.Itoa(i), int64(i)); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecArgs("INSERT INTO wr VALUES(?,?)", "k"+strconv.Itoa(i%7), int64(i)); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecArgs("INSERT INTO wr2 VALUES(?,?)", "p"+strconv.Itoa(i), "v"+strconv.Itoa(i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		// Empty each table with one statement.
		for _, stmt := range []string{"DELETE FROM t", "DELETE FROM wr", "DELETE FROM wr2"} {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		check := func(tag string) {
			t.Helper()
			queries := "PRAGMA integrity_check;\nSELECT count(*) FROM t;\nSELECT count(*) FROM wr;\nSELECT count(*) FROM wr2;\n"
			got := runSQLite(t, path, queries)
			if got == "" || got[0] != 'o' {
				t.Fatalf("%s: C answered %q", tag, got)
			}
			if e := trimRows(queryText(t, db, "PRAGMA integrity_check")); e != "ok" {
				t.Fatalf("%s: engine integrity: %s", tag, e)
			}
		}
		check("after deleting everything")
		// Everything works again: rows, indexes and full scans.
		tx, err = db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 20; i++ {
			if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?,?)", int64(i), "again"+strconv.Itoa(i), int64(i)); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecArgs("INSERT INTO wr VALUES('z', ?)", int64(i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		check("after reusing")
		if got := runSQLite(t, path, "SELECT count(*) FROM t WHERE b = 'again7';\nSELECT count(*) FROM t WHERE lower(b) = 'again7';\nSELECT count(*) FROM t WHERE c = 7;\nSELECT count(*) FROM wr WHERE n = 7;\n"); got != "1\n1\n1\n1\n" {
			t.Fatalf("indexed lookups after reuse: %q", got)
		}
		// A VACUUM after all that keeps it sound.
		if err := db.Vacuum(); err != nil {
			t.Fatal(err)
		}
		check("after VACUUM")
		if got := runSQLite(t, path, "SELECT count(*) FROM t;\nSELECT count(*) FROM wr;\n"); got != "20\n20\n" {
			t.Fatalf("after VACUUM: %q", got)
		}
		db.Close()
	}
}
