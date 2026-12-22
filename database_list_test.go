package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDatabaseListAttached(t *testing.T) {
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
	aux.Close()
	if _, err := db.Exec("ATTACH '" + auxPath + "' AS aux"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("PRAGMA database_list")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	if !strings.Contains(got, "0|main|"+mainPath) || !strings.Contains(got, "1|aux|"+auxPath) {
		t.Fatalf("database_list:\n%s", got)
	}
	if _, err := db.Exec("DETACH aux"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("PRAGMA database_list")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rowsText(collect(t, rows)), "aux") {
		t.Fatal("detached database still listed")
	}
}
