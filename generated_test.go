package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestGeneratedColumnsWriteRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gen.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT GENERATED ALWAYS AS (a + 1) VIRTUAL, c INT GENERATED ALWAYS AS (a * 2) STORED)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Insert("t", Int(5), Null(), Null()); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Insert("t", Int(9), Null(), Null()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET a = 7 WHERE a = 5"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a,b,c FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	if !strings.Contains(got, "7|8|14") || !strings.Contains(got, "9|10|18") {
		t.Fatalf("generated values:\n%s", got)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "7|8|14") || !strings.Contains(out, "9|10|18") {
		t.Fatalf("SQLite sees generated values:\n%s", out)
	}
}

func TestExistingGeneratedTableWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gen2.db")
	runSQLite(t, path, `
CREATE TABLE t(a INT, b INT GENERATED ALWAYS AS (a + 1) VIRTUAL, c INT GENERATED ALWAYS AS (a * 2) STORED);
INSERT INTO t(a) VALUES (3);
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO t(a) VALUES (4)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET a = 6 WHERE a = 3"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "4|5|8") || !strings.Contains(out, "6|7|12") {
		t.Fatalf("existing generated writes:\n%s", out)
	}
}
