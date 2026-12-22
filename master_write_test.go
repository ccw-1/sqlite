package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWritableSchemaMasterDML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mw.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"CREATE TABLE t(a INT)",
		"CREATE INDEX i ON t(a)",
		"PRAGMA writable_schema=ON",
		"UPDATE sqlite_master SET sql='CREATE TABLE t(a INT, b TEXT)' WHERE name='t'",
		"DELETE FROM sqlite_master WHERE name='i'",
		"INSERT INTO sqlite_master(type,name,tbl_name,rootpage,sql) VALUES('table','u','u',0,'CREATE TABLE u(z INT)')",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	queries := []string{
		"PRAGMA table_info(t)",
		"PRAGMA index_list(t)",
		"PRAGMA table_info(u)",
		"SELECT type,name FROM sqlite_master ORDER BY rowid",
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
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	for _, q := range []string{"PRAGMA table_info(t)", "PRAGMA table_info(u)", "PRAGMA index_list(t)", "SELECT type,name FROM sqlite_master ORDER BY rowid"} {
		rows, err := db2.Query(q)
		if err != nil {
			t.Fatalf("reopen %s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got != want {
			t.Errorf("reopen %s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
