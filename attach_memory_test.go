package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachMemory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "am.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("ATTACH ':memory:' AS m; CREATE TABLE m.t(a INT); INSERT INTO m.t VALUES (1),(2); CREATE TABLE main.u(b INT); INSERT INTO main.u VALUES (3)"); err != nil {
		t.Fatal(err)
	}
	q := "SELECT a FROM m.t ORDER BY a; SELECT b FROM main.u"
	rows, err := db.Query("SELECT a FROM m.t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1\n2" {
		t.Fatalf("memory rows: %q", got)
	}
	if _, err := db.Exec("DETACH m"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ATTACH ':memory:' AS m"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("SELECT * FROM m.t"); err == nil {
		t.Fatal("new memory attachment should be empty")
	}
	_ = q
}
