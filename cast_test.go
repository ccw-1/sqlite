package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCastExpressions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cast.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1, '12.9')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT CAST(1 AS TEXT), CAST(1.0 AS TEXT), CAST(-2.5 AS INTEGER) FROM t",
		"SELECT CAST('123abc' AS INTEGER), CAST('12.9abc' AS INTEGER), CAST('abc' AS INTEGER) FROM t",
		"SELECT CAST('12.9' AS NUMERIC), CAST(1.0 AS NUMERIC), CAST('1.0' AS NUMERIC) FROM t",
		"SELECT CAST(a AS REAL), CAST(b AS REAL), CAST(b AS NUMERIC), CAST(a AS BLOB) FROM t",
		"SELECT typeof(CAST(a AS BLOB)), typeof(CAST(b AS TEXT)), CAST(x'4142' AS TEXT) FROM t",
		"SELECT CAST(a AS INTEGER) + 2 FROM t WHERE CAST(b AS REAL) > 10",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}

func TestReplaceInto(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "replace.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT UNIQUE)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1, 'a')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("REPLACE INTO t VALUES (1, 'b')"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT id, v FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1|b" {
		t.Fatalf("got %q", got)
	}
}

func TestBlobLiteralAndCastInDML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "castdml.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b BLOB)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (CAST('7' AS INTEGER), x'00ff')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET b = CAST(a AS BLOB)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a, hex(b), typeof(b) FROM t WHERE CAST(a AS TEXT) = '7'")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	if got != "7|37|blob" {
		t.Fatalf("got %q", got)
	}
}
