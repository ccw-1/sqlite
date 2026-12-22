package sqlite

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestPreparedStatements(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stmt.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	ins, err := db.Prepare("INSERT INTO t VALUES (?,?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if _, err := ins.Exec(i, "v"); err != nil {
			t.Fatal(err)
		}
	}
	sel, err := db.Prepare("SELECT b FROM t WHERE a = ?")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		rows, err := sel.Query(i)
		if err != nil {
			t.Fatal(err)
		}
		got := collect(t, rows)
		if len(got) != 1 || got[0][0].Text(EncUTF8) != "v" {
			t.Fatalf("prepare query %d: %#v", i, got)
		}
	}
	// A literal SELECT is parsed once and reused from the cache.
	for i := 0; i < 3; i++ {
		rows, err := db.Query("SELECT count(*) FROM t")
		if err != nil {
			t.Fatal(err)
		}
		collect(t, rows)
	}
	db.stmtMu.Lock()
	n := len(db.stmtCache)
	db.stmtMu.Unlock()
	if n == 0 {
		t.Fatal("statement cache is empty")
	}
	if err := ins.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ins.Query(); !errors.Is(err, ErrDone) {
		t.Fatalf("closed statement: %v", err)
	}
}

func TestPreparedStatementInTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stmttx.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ins, err := tx.Prepare("INSERT INTO t VALUES (?,?)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ins.Exec(1, "x"); err != nil {
		t.Fatal(err)
	}
	sel, err := tx.Prepare("SELECT b FROM t WHERE a=1")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := sel.Query()
	if err != nil {
		t.Fatal(err)
	}
	got := collect(t, rows)
	if len(got) != 1 || got[0][0].Text(EncUTF8) != "x" {
		t.Fatalf("transaction statement: %#v", got)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareValidation(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "val.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	good := []string{
		"SELECT b FROM t WHERE a = ?",
		"SELECT * FROM t",
		"SELECT (SELECT max(a) FROM t) FROM t",
		"SELECT * FROM (SELECT a FROM t) AS x",
		"UPDATE t SET b = ? WHERE a = ?",
		"DELETE FROM t WHERE a = ?",
		"INSERT INTO t VALUES (?,?)",
		"INSERT INTO t (a,b) VALUES (?,?)",
		"CREATE TABLE x(a)",
		"CREATE INDEX ix ON t(a)",
	}
	for _, q := range good {
		if _, err := db.Prepare(q); err != nil {
			t.Errorf("Prepare(%q): %v", q, err)
		}
	}
	bad := []string{
		"SELEC * FROM t",
		"SELECT * FROM",
		"UPDATE t SET",
		"DELETE FROM",
		"INSERT INTO",
		"INSERT INTO t VALUES",
		"SELECT * FROM t WHERE",
	}
	for _, q := range bad {
		if _, err := db.Prepare(q); err == nil {
			t.Errorf("Prepare(%q) succeeded", q)
		}
	}
}
