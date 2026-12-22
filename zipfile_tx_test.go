package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func zipNames(t *testing.T, db *DB) string {
	t.Helper()
	rows, err := db.Query("SELECT name FROM z ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(rowsText(collect(t, rows)))
}

func TestZipFileTransactionRollback(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "z.zip")
	original := []zipEntry{
		{name: "a.txt", mode: 0100644, method: 8, data: []byte("a")},
		{name: "b.txt", mode: 0100644, method: 8, data: []byte("b")},
	}
	if err := writeZipEntries(zipPath, original); err != nil {
		t.Fatal(err)
	}
	db, err := Create(filepath.Join(dir, "z.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE VIRTUAL TABLE z USING zipfile('" + zipPath + "')"); err != nil {
		t.Fatal(err)
	}
	if got := zipNames(t, db); got != "a.txt\nb.txt" {
		t.Fatalf("initial entries: %q", got)
	}

	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM z WHERE name='a.txt'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if got := zipNames(t, db); got != "a.txt\nb.txt" {
		t.Fatalf("after rollback: %q", got)
	}

	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("SAVEPOINT s"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM z WHERE name='b.txt'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ROLLBACK TO s"); err != nil {
		t.Fatal(err)
	}
	if got := zipNames(t, db); got != "a.txt\nb.txt" {
		t.Fatalf("after rollback to savepoint: %q", got)
	}
	if _, err := db.Exec("INSERT INTO z(name,data) VALUES ('c.txt','c')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("RELEASE s"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	if got := zipNames(t, db); got != "a.txt\nb.txt\nc.txt" {
		t.Fatalf("after commit: %q", got)
	}
	if err := writeZipEntries(zipPath, original); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM z WHERE name='a.txt'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	if got := zipNames(t, db); got != "b.txt" {
		t.Fatalf("after committed delete: %q", got)
	}
}
