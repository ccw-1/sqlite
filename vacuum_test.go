package sqlite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVacuumInto(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	dst := filepath.Join(dir, "dst.db")
	db, err := Create(src, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, a TEXT UNIQUE);
		CREATE INDEX ia ON t(a);
		CREATE TABLE log(x TEXT);
		CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log VALUES (new.a); END;
		CREATE VIEW v AS SELECT a FROM t;
		INSERT INTO t(a) VALUES ('b'),('a'),('c');
		DELETE FROM t WHERE a='b';`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("VACUUM INTO '" + dst + "'"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT id, a FROM t ORDER BY id",
		"SELECT * FROM log ORDER BY x",
		"SELECT * FROM v ORDER BY a",
		"SELECT name FROM sqlite_master WHERE type IN ('table','index','trigger','view') ORDER BY name",
		"PRAGMA integrity_check",
	}
	for _, q := range queries {
		got := strings.TrimSpace(runSQLite(t, dst, q+";"))
		if got == "" {
			t.Errorf("%s: empty from destination", q)
		}
	}
	if got := strings.TrimSpace(runSQLite(t, dst, "SELECT id,a FROM t ORDER BY id;")); got != "2|a\n3|c" {
		t.Fatalf("destination rows: %q", got)
	}
	if got := strings.TrimSpace(runSQLite(t, dst, "SELECT x FROM log ORDER BY x;")); got != "a\nb\nc" {
		t.Fatalf("destination trigger log: %q", got)
	}
	// The source still has its rows and the destination is independent.
	if _, err := db.Exec("INSERT INTO t(a) VALUES ('d')"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(runSQLite(t, dst, "SELECT count(*) FROM t;")); got != "2" {
		t.Fatalf("destination changed with source: %q", got)
	}
	if _, err := db.Exec("VACUUM INTO '" + dst + "'"); err == nil {
		t.Fatal("VACUUM INTO overwrote an existing file")
	}
}

func TestVacuumInPlace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "vacuum.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); CREATE INDEX ib ON t(b)"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES (?, 'value')", i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("DELETE FROM t WHERE a < 150"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("VACUUM"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*), min(a), max(a) FROM t;")); got != "ok\n50|150|199" {
		t.Fatalf("after vacuum: %q", got)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (200, 'after')"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(runSQLite(t, path, "SELECT count(*) FROM t;")); got != "51" {
		t.Fatalf("write after vacuum: %q", got)
	}
}
