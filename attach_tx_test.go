package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachInsideTransaction(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	auxPath := filepath.Join(dir, "aux.db")
	db, err := Create(mainPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	aux, err := Create(auxPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aux.Exec("CREATE TABLE u(b TEXT); INSERT INTO u VALUES ('x')"); err != nil {
		t.Fatal(err)
	}
	aux.Close()
	if _, err := db.Exec("BEGIN; INSERT INTO t VALUES (2); ATTACH '" + auxPath + "' AS aux"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT b FROM aux.u")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "x" {
		t.Fatalf("attached read %q", got)
	}
	if _, err := db.Exec("INSERT INTO aux.u VALUES ('y')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DETACH aux"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("SELECT * FROM aux.u"); err == nil {
		t.Fatal("detached database still queryable")
	}
	rows, err = db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("main rows %q", got)
	}
}
