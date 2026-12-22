package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDropIndexAndTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drop.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, a TEXT UNIQUE, b INT);
CREATE INDEX ib ON t(b);
INSERT INTO t(a,b) VALUES ('one',1),('two',2);
`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP INDEX ib"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE INDEX ib ON t(b)"); err != nil {
		t.Fatalf("recreate dropped index: %v", err)
	}
	if _, err := db.Exec("DROP INDEX ib"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP TABLE t"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("SELECT * FROM t"); err == nil {
		t.Fatal("dropped table still readable")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM sqlite_master WHERE name IN ('t','ib','sqlite_autoindex_t_1'); SELECT count(*) FROM sqlite_sequence")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "0") {
		t.Fatalf("drop:\n%s", out)
	}
	if _, err := db.Exec("CREATE TABLE t(x INT); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatalf("recreate after drop: %v", err)
	}
}

func TestDropIfExistsAndAutoIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drop2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("DROP TABLE IF EXISTS nope; DROP INDEX IF EXISTS nope"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a TEXT UNIQUE)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP INDEX sqlite_autoindex_t_1"); err == nil {
		t.Fatal("automatic index dropped")
	}
	if _, err := db.Exec("DROP TABLE t"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check;")
	if !strings.Contains(out, "ok") {
		t.Fatalf("drop autoindex table:\n%s", out)
	}
}
