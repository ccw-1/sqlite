package sqlite

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestExpressionIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "expr.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'Alpha',5),(2,'Beta',10); CREATE INDEX il ON t(lower(b))"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(3), Text("ALPHA"), Int(20)); err != nil {
		t.Fatal(err)
	}
	if err := db.Update("t", 2, Int(2), Text("GAMMA"), Int(11)); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete("t", 3); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a FROM t WHERE lower(b)='alpha' ORDER BY a",
		"SELECT a FROM t WHERE lower(b)='gamma' ORDER BY a",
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
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t INDEXED BY il;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2") {
		t.Fatalf("expression index:\n%s", out)
	}
}

func TestPartialIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "partial.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER); CREATE INDEX ip ON t(b) WHERE c>10"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'x',5),(2,'x',15),(3,'y',20);"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(4), Text("z"), Int(30)); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete("t", 2); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a FROM t WHERE b='z' AND c>10 ORDER BY a",
		"SELECT a FROM t WHERE b='y' AND c>10 ORDER BY a",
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
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t WHERE c>10;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2") {
		t.Fatalf("partial index:\n%s", out)
	}
}

func TestPartialUniqueIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "partialu.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER); CREATE UNIQUE INDEX up ON t(b) WHERE c>0; INSERT INTO t VALUES (1,'x',0),(2,'x',0),(3,'y',1);"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(4), Text("y"), Int(2)); !errors.Is(err, ErrConstraint) {
		t.Fatalf("partial unique duplicate: %v", err)
	}
	if _, err := db.Insert("t", Int(4), Text("x"), Int(0)); err != nil {
		t.Fatalf("partial unique outside predicate: %v", err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t WHERE c>0;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1") {
		t.Fatalf("partial unique:\n%s", out)
	}
}

func TestExistingExpressionAndPartialIndexes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing_ep.db")
	runSQLite(t, path, `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER);
INSERT INTO t VALUES (1,'Alpha',5),(2,'Beta',15);
CREATE INDEX il ON t(lower(b));
CREATE INDEX ip ON t(b) WHERE c>10;
CREATE UNIQUE INDEX up ON t(b) WHERE c>0;
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Insert("t", Int(3), Text("gamma"), Int(20)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(4), Text("Beta"), Int(30)); !errors.Is(err, ErrConstraint) {
		t.Fatalf("existing partial unique: %v", err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a FROM t WHERE lower(b)='gamma';")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3") {
		t.Fatalf("existing expression/partial:\n%s", out)
	}
}
