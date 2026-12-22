package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWithoutRowidWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wr.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(a TEXT, b INT, c TEXT, PRIMARY KEY(b,a)) WITHOUT ROWID`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('x',1,'one'),('y',2,'two'),('z',3,'three')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('y',2,'dup')"); err == nil {
		t.Fatal("duplicate primary key accepted")
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('n',NULL,'null')"); err == nil {
		t.Fatal("NULL primary key accepted")
	}
	if _, err := db.Exec("UPDATE t SET c = 'ONE' WHERE a = 'x'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET a = 'w' WHERE a = 'y'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t WHERE b = 3"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY b,a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "w|2|two") || !strings.Contains(out, "x|1|ONE") || strings.Contains(out, "z|") {
		t.Fatalf("without rowid:\n%s", out)
	}
	rows, err := db.Query("SELECT count(*) FROM t WHERE b >= 1")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	if !strings.Contains(got, "2") {
		t.Fatalf("query after writes:\n%s", got)
	}
}

func TestExistingWithoutRowidWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wr2.db")
	runSQLite(t, path, `
CREATE TABLE t(a TEXT, b INT, c TEXT, PRIMARY KEY(b,a)) WITHOUT ROWID;
INSERT INTO t VALUES ('x',1,'one'),('y',2,'two');
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO t VALUES ('z',3,'three')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET c = 'TWO' WHERE a = 'y'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t WHERE a = 'x'"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY b,a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "y|2|TWO") || !strings.Contains(out, "z|3|three") || strings.Contains(out, "x|") {
		t.Fatalf("existing without rowid:\n%s", out)
	}
}

func TestWithoutRowidSplitsAndDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wr3.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a TEXT, b INT, c TEXT, PRIMARY KEY(b,a)) WITHOUT ROWID"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 800; i++ {
		if _, err := tx.Insert("t", Text(string(rune('a'+i%26))), Int(int64(i)), Text(strings.Repeat("v", 30))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t WHERE b >= 100 AND b < 700"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET a = 'z' WHERE b = 799"); err != nil {
		t.Fatal(err)
	}

	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t; SELECT count(*) FROM t WHERE b >= 100 AND b < 700;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "200") || !strings.Contains(out, "0") {
		t.Fatalf("without rowid splits:\n%s", out)
	}
	if _, err := db.Exec("DELETE FROM t"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ('a',1,'one'),('b',2,'two')"); err != nil {
		t.Fatal(err)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM t ORDER BY b;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "a|1") || !strings.Contains(out, "b|2") {
		t.Fatalf("without rowid after delete-all:\n%s", out)
	}
}
