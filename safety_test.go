package sqlite

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefuseUnsafeSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, sql := range []string{
		"CREATE TABLE f(x) STRICT",
	} {
		if _, err := db.CreateTable(sql); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: %v", sql, err)
		}
	}
	if _, err := db.CreateTable("CREATE TABLE e(x) WITHOUT ROWID"); !errors.Is(err, ErrConstraint) {
		t.Errorf("WITHOUT ROWID without a key: %v", err)
	}
}

func TestWriteToPlainIndexedTable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "i.db")
	runSQLite(t, path, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); CREATE INDEX bi ON t(b);")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Insert("t", Int(1), Text("x")); err != nil {
		t.Fatalf("insert into indexed table: %v", err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT b FROM t INDEXED BY bi;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "x") {
		t.Fatalf("indexed insert:\n%s", out)
	}
}

func TestDuplicateRowidAndAtomicMultiRow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.CreateTable("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(1), Text("one")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(1), Text("again")); !errors.Is(err, ErrConstraint) {
		t.Fatalf("duplicate rowid: %v", err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (2,'two'),(2,'again');"); !errors.Is(err, ErrConstraint) {
		t.Fatalf("multi-row duplicate: %v", err)
	}
	tab, _ := db.Table("t")
	var n int
	_ = db.ScanTable(tab, func(_ int64, _ []Value) error { n++; return nil })
	if n != 1 {
		t.Fatalf("multi-row insert was not atomic: %d rows", n)
	}
	if _, err := db.Insert("t", Int(1), Text("x"), Text("extra")); !errors.Is(err, ErrConstraint) {
		t.Fatalf("too many values: %v", err)
	}
}

func TestCloseWithOpenTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "close.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); !errors.Is(err, ErrBusy) {
		t.Fatalf("Close with open transaction: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}
