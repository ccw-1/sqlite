package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestInsertSelect(t *testing.T) {
	path := filepath.Join(t.TempDir(), "insel.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE src(a INT, b TEXT);
CREATE TABLE dst(id INTEGER PRIMARY KEY, a INT UNIQUE, b TEXT, c TEXT);
INSERT INTO src VALUES (1,'one'),(2,'two'),(3,'three');
`); err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec("INSERT INTO dst(a,b) SELECT a,b FROM src WHERE a >= 2")
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 2 {
		t.Fatalf("insert select affected %d", res.RowsAffected)
	}
	if _, err := db.Exec("INSERT OR IGNORE INTO dst(a,b) SELECT a,b FROM src"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT id,a,b,c FROM dst ORDER BY id;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|one|") || !strings.Contains(out, "2|two|") || !strings.Contains(out, "3|three|") || strings.Contains(out, "4|") {
		t.Fatalf("insert select:\n%s", out)
	}
	if _, err := db.Exec("INSERT INTO dst(a,b) SELECT a FROM src"); err == nil {
		t.Fatal("column count mismatch accepted")
	}
}
