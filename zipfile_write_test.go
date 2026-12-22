package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestZipFileWrites(t *testing.T) {
	if !oracleHasModule(t, "zipfile") {
		t.Skip("oracle has no zipfile module")
	}
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "w.zip")
	if err := writeZipEntries(zipPath, []zipEntry{
		{name: "a.txt", mode: 0100644, method: 8, data: []byte("old")},
		{name: "b.txt", mode: 0100644, method: 8, data: []byte("keep")},
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "z.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE VIRTUAL TABLE z USING zipfile('" + zipPath + "')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO z(name,data) VALUES ('c.txt','new')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE z SET data='changed' WHERE name='a.txt'"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("DELETE FROM z WHERE name='b.txt'"); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	q := "SELECT name,hex(data) FROM z ORDER BY name"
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
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
