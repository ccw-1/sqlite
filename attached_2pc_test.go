package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAttached2PCRecovery(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	auxPath := filepath.Join(dir, "aux.db")
	db, err := Create(mainPath, Options{})
	if err != nil {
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
	if _, err := db.Exec("BEGIN; INSERT INTO aux.u VALUES ('y')"); err != nil {
		t.Fatal(err)
	}
	if err := db.prepareAttached2PC(); err != nil {
		t.Fatal(err)
	}
	if err := db.commitAttached(); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after the attached commit and before the main commit.
	if _, err := db.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := Open(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recovered.Query("PRAGMA integrity_check"); err != nil {
		t.Fatal(err)
	}
	recovered.Close()
	check, err := Open(auxPath)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := check.Query("SELECT b FROM u ORDER BY b")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "x" {
		t.Fatalf("recovered aux %q", got)
	}
	check.Close()

	db, err = Create(mainPath, Options{Overwrite: false})
	if err != nil {
		db, err = Open(mainPath)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("ATTACH '" + auxPath + "' AS aux"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN; INSERT INTO aux.u VALUES ('z'); COMMIT"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	check, err = Open(auxPath)
	if err != nil {
		t.Fatal(err)
	}
	rows, err = check.Query("SELECT b FROM u ORDER BY b")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "x\nz" {
		t.Fatalf("committed aux %q", got)
	}
	check.Close()
}
