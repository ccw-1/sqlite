package sqlite

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestDescendingIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "desc.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	for i := 0; i < 500; i++ {
		if err := tx.InsertRowid("t", int64(i+1), Null(), Text(strings.Repeat("x", 1+i%20))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE INDEX id ON t(b DESC)"); err != nil {
		t.Fatal(err)
	}
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	q, err := parseSelect("SELECT a,b FROM t ORDER BY b DESC LIMIT 10")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.resolve(tab); err != nil {
		t.Fatal(err)
	}
	plan, err := db.chooseIndex(q, tab)
	if err != nil || plan == nil || !plan.order {
		t.Fatalf("descending plan: %#v %v", plan, err)
	}
	queries := []string{
		"SELECT a,b FROM t ORDER BY b DESC LIMIT 10",
		"SELECT a,b FROM t INDEXED BY id WHERE b='xxx' ORDER BY a",
	}
	for _, sql := range queries {
		rows, err := db.Query(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		got := rowsText(collect(t, rows))
		want := runSQLite(t, db.Path(), sql+"\n")
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", sql, got, want)
		}
	}
	if err := db.Delete("t", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(501), Text("after")); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, db.Path(), "PRAGMA integrity_check; SELECT count(*) FROM t INDEXED BY id;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "500") {
		t.Fatalf("descending integrity:\n%s", out)
	}
}

func TestNoCaseUniqueIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nocase.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, s TEXT); INSERT INTO t VALUES (1,'Alpha'),(2,'Beta'); CREATE UNIQUE INDEX us ON t(s COLLATE NOCASE);"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(3), Text("alpha")); !errors.Is(err, ErrConstraint) {
		t.Fatalf("nocase duplicate: %v", err)
	}
	if _, err := db.Insert("t", Int(3), Text("Gamma")); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, db.Path(), "PRAGMA integrity_check; SELECT count(*) FROM t INDEXED BY us;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3") {
		t.Fatalf("nocase:\n%s", out)
	}
}

func TestExistingOrderedIndexes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing_order.db")
	runSQLite(t, path, `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c TEXT);
INSERT INTO t VALUES (1,'b','Alpha'),(2,'a','beta'),(3,'c','Gamma');
CREATE INDEX ib ON t(b DESC);
CREATE UNIQUE INDEX ic ON t(c COLLATE NOCASE);
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Insert("t", Int(4), Text("d"), Text("alpha")); !errors.Is(err, ErrConstraint) {
		t.Fatalf("existing nocase duplicate: %v", err)
	}
	if _, err := db.Insert("t", Int(4), Text("d"), Text("Delta")); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT b FROM t INDEXED BY ib ORDER BY b DESC;")
	if !strings.Contains(out, "ok") {
		t.Fatalf("existing ordered indexes:\n%s", out)
	}
}
