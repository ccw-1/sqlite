package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDBStat(t *testing.T) {
	if !oracleAtLeast(t, 3, 54) {
		t.Skip("oracle is older than 3.54")
	}

	path := filepath.Join(t.TempDir(), "ds.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a,b); CREATE INDEX ia ON t(a); INSERT INTO t VALUES (1,'x'),(2,'y'),(3,'z'); CREATE VIRTUAL TABLE d USING dbstat"); err != nil {
		t.Fatal(err)
	}
	q := "SELECT name,path,pageno,pagetype,ncell,payload,unused,mx_payload,pgoffset,pgsize FROM d ORDER BY pageno"
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(runSQLite(t, path, q+";"))
	if got != want {
		t.Fatalf("dbstat mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	path = filepath.Join(t.TempDir(), "ds2.db")
	db, err = Create(path, Options{PageSize: 4096})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a,b); INSERT INTO t VALUES (1,zeroblob(9000)); CREATE VIRTUAL TABLE d USING dbstat"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	got = strings.TrimSpace(rowsText(collect(t, rows)))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want = strings.TrimSpace(runSQLite(t, path, q+";"))
	if got != want {
		t.Fatalf("overflow dbstat mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
