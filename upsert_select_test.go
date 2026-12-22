package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUpsertInsertSelect(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usel.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT); CREATE TABLE s(id INT, v TEXT); INSERT INTO t VALUES(1,'old'); INSERT INTO s VALUES(1,'a'),(2,'b')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t SELECT id,v FROM s ON CONFLICT(id) DO UPDATE SET v=excluded.v"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT id,v FROM t ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1|a\n2|b" {
		t.Fatalf("got %q", got)
	}
	if _, err := db.Exec("INSERT INTO t SELECT id,v FROM s ON CONFLICT(id) DO NOTHING"); err != nil {
		t.Fatal(err)
	}
}
