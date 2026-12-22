package sqlite

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestUniqueIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uniq.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'x',10),(2,'y',20); CREATE UNIQUE INDEX ub ON t(b)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(3), Text("x"), Int(30)); !errors.Is(err, ErrConstraint) {
		t.Fatalf("duplicate unique insert: %v", err)
	}
	if _, err := db.Insert("t", Int(3), Text("z"), Int(30)); err != nil {
		t.Fatal(err)
	}
	if err := db.Update("t", 3, Int(3), Text("y"), Int(31)); !errors.Is(err, ErrConstraint) {
		t.Fatalf("duplicate unique update: %v", err)
	}
	if err := db.Delete("t", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(4), Text("y"), Int(40)); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t INDEXED BY ub;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3") {
		t.Fatalf("sqlite unique:\n%s", out)
	}
}

func TestUniqueIndexRejectsDuplicateRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uniq2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES (1,'x'),(2,'x');"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE UNIQUE INDEX ub ON t(b)"); !errors.Is(err, ErrConstraint) {
		t.Fatalf("unique over duplicates: %v", err)
	}
	idx, err := db.Indexes()
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range idx {
		if x.Name == "ub" {
			t.Fatal("failed unique index was left in the schema")
		}
	}
}

func TestWriteExistingSQLiteUniqueIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uniq3.db")
	runSQLite(t, path, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES(1,'x'); CREATE UNIQUE INDEX ub ON t(b);")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Insert("t", Int(2), Text("x")); !errors.Is(err, ErrConstraint) {
		t.Fatalf("existing unique insert: %v", err)
	}
	if _, err := db.Insert("t", Int(2), Text("y")); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2") {
		t.Fatalf("existing unique:\n%s", out)
	}
}

func TestCompositeUniqueIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uniq4.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b INTEGER, c INTEGER); CREATE UNIQUE INDEX ubc ON t(b,c); INSERT INTO t VALUES(1,1,2),(2,1,3);"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(3), Int(1), Int(2)); !errors.Is(err, ErrConstraint) {
		t.Fatalf("composite duplicate: %v", err)
	}
	if _, err := db.Insert("t", Int(3), Int(2), Int(2)); err != nil {
		t.Fatal(err)
	}
}
