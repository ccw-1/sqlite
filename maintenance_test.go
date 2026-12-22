package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDropTrigger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drop_trg.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); CREATE TABLE log(x INT); CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log VALUES (NEW.a); END; INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP TRIGGER tr"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP TRIGGER IF EXISTS tr"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM log; SELECT count(*) FROM sqlite_master WHERE type='trigger';")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1") || !strings.Contains(out, "0") {
		t.Fatalf("drop trigger:\n%s", out)
	}
}

func TestReindex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reindex.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT UNIQUE); CREATE INDEX ib ON t(b); INSERT INTO t VALUES (1,'one'),(2,'two'),(3,'three')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("REINDEX ib"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("REINDEX t"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("REINDEX"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("REINDEX no_such"); err == nil {
		t.Fatal("missing reindex target accepted")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t; SELECT count(*) FROM t WHERE b='two';")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3") || !strings.Contains(out, "1") {
		t.Fatalf("reindex:\n%s", out)
	}
}
