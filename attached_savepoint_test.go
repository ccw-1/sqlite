package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachedSavepoints(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	auxPath := filepath.Join(dir, "aux.db")
	db, err := Create(mainPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	aux, err := Create(auxPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aux.Exec("CREATE TABLE u(b INT); INSERT INTO u VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	aux.Close()
	if _, err := db.Exec("ATTACH '" + auxPath + "' AS aux"); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		rows, err := db.Query("SELECT b FROM aux.u ORDER BY b")
		if err != nil {
			t.Fatal(err)
		}
		got := strings.ReplaceAll(strings.TrimSpace(rowsText(collect(t, rows))), "\n", ",")
		if got != want {
			t.Fatalf("aux rows %q want %q", got, want)
		}
	}
	if _, err := db.Exec("BEGIN; INSERT INTO aux.u VALUES (2); SAVEPOINT s; INSERT INTO aux.u VALUES (3); ROLLBACK TO s; RELEASE s; COMMIT"); err != nil {
		t.Fatal(err)
	}
	check("1,2")
	if _, err := db.Exec("BEGIN; SAVEPOINT s; INSERT INTO aux.u VALUES (4); ROLLBACK TO s; RELEASE s; COMMIT"); err != nil {
		t.Fatal(err)
	}
	check("1,2")
	if _, err := db.Exec("BEGIN; SAVEPOINT s; INSERT INTO aux.u VALUES (5); SAVEPOINT t; INSERT INTO aux.u VALUES (6); ROLLBACK TO t; RELEASE t; RELEASE s; COMMIT"); err != nil {
		t.Fatal(err)
	}
	check("1,2,5")
}
