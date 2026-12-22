package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestIndexMaintenanceOnUpdateAndDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maint.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c INTEGER);
CREATE INDEX ia ON t(a);
CREATE UNIQUE INDEX ib ON t(b);
CREATE INDEX ic ON t(c) WHERE c > 0;
`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1200; i++ {
		if err := tx.InsertRowid("t", int64(i+1), Null(), Int(int64(i%50)), Text(fmt.Sprintf("k%05d", i)), Int(int64(i%5))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET c = 7 WHERE id >= 100 AND id < 400"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET b = 'changed' WHERE id = 500"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET a = 99, c = -1 WHERE id >= 900 AND id < 1100"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t WHERE id >= 200 AND id < 350"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check;")
	if !strings.Contains(out, "ok") {
		t.Fatalf("integrity:\n%s", out)
	}
	for _, sql := range []string{
		"SELECT count(*) FROM t WHERE a = 99",
		"SELECT count(*) FROM t WHERE a = 3",
		"SELECT count(*) FROM t WHERE b = 'changed'",
		"SELECT count(*) FROM t WHERE c > 0",
		"SELECT count(*) FROM t INDEXED BY ib",
		"SELECT id,a,b,c FROM t WHERE a = 99 ORDER BY id LIMIT 5",
	} {
		rows, err := db.Query(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		got := rowsText(collect(t, rows))
		want := runSQLite(t, path, sql+"\n")
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", sql, got, want)
		}
	}
}
