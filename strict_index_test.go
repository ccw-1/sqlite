package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestStrictTableIndexTrigger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "strict.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(a INT, b TEXT) STRICT;
CREATE INDEX ia ON t(a);
CREATE TABLE log(x INT) STRICT;
CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log VALUES (new.a); END;
INSERT INTO t VALUES (1,'x'),(2,'y'),(3,'z');`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"SELECT b FROM t WHERE a=2",
		"SELECT a FROM t ORDER BY a DESC",
		"SELECT * FROM log ORDER BY x",
		"PRAGMA integrity_check",
	} {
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
