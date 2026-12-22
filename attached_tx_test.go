package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachedWriteTransaction(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	auxPath := filepath.Join(dir, "aux.db")
	db, err := Create(mainPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT)"); err != nil {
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
	if _, err := db.Exec("ATTACH '" + auxPath + "' AS aux"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN; INSERT INTO t VALUES (1); INSERT INTO aux.u VALUES ('y')"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT b FROM aux.u ORDER BY b")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "x\ny" {
		t.Fatalf("uncommitted aux %q", got)
	}
	if _, err := db.Exec("DETACH aux"); err == nil {
		t.Fatal("DETACH with pending attached transaction accepted")
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	check, err := Open(auxPath)
	if err != nil {
		t.Fatal(err)
	}
	rows, err = check.Query("SELECT b FROM u ORDER BY b")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "x\ny" {
		t.Fatalf("committed aux %q", got)
	}
	check.Close()
	if _, err := db.Exec("BEGIN; INSERT INTO aux.u VALUES ('z'); ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	check, _ = Open(auxPath)
	rows, err = check.Query("SELECT count(*) FROM u")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("rolled back aux %q", got)
	}
	check.Close()
}
