package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCreateTableAs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ctas.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE src(a INT, b TEXT); INSERT INTO src VALUES (1,'one'),(2,'two'),(3,'three')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE dst AS SELECT a,b FROM src WHERE a >= 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE empty AS SELECT a FROM src WHERE 0"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS dst AS SELECT a FROM src"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM dst ORDER BY a; SELECT count(*) FROM empty; PRAGMA table_info(empty);")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2|two") || !strings.Contains(out, "3|three") || strings.Contains(out, "1|one") {
		t.Fatalf("ctas:\n%s", out)
	}
	if _, err := db.Exec("CREATE TABLE dst AS SELECT a FROM src"); err == nil {
		t.Fatal("duplicate CREATE TABLE AS accepted")
	}
}
