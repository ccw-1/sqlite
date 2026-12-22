package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSQLiteDBPage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dbp.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a,b); INSERT INTO t VALUES (1,'x'),(2,'y'); CREATE VIRTUAL TABLE p USING sqlite_dbpage"); err != nil {
		t.Fatal(err)
	}
	q := "SELECT pgno, hex(data) FROM p ORDER BY pgno"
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
		t.Fatalf("dbpage mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
