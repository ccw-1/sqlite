package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRTreeTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE VIRTUAL TABLE r USING rtree(id, minX, maxX, minY, maxY)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("PRAGMA table_info(r)")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); !strings.Contains(got, "minX") || !strings.Contains(got, "maxY") {
		t.Fatalf("table_info: %s", got)
	}
	if _, err := db.Exec("INSERT INTO r VALUES (1, 0, 10, 0, 10), (2, 20, 30, 20, 30)"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT id,minX,maxX FROM r WHERE minX <= 5 AND maxX >= 5 ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1|0.0|10.0" {
		t.Fatalf("rtree query: %q", got)
	}
	if _, err := db.Exec("UPDATE r SET maxX=15 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM r WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT count(*), max(maxX) FROM r")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1|15.0" {
		t.Fatalf("after dml: %q", got)
	}
}
