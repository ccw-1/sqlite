package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestIndexIncrementalDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "del.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c INTEGER);
CREATE INDEX ia ON t(a);
CREATE UNIQUE INDEX ib ON t(b);
CREATE INDEX ie ON t(lower(b));
CREATE INDEX ip ON t(c) WHERE c > 0;
`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2500; i++ {
		if err := tx.InsertRowid("t", int64(i+1), Null(), Int(int64(i%80)), Text(fmt.Sprintf("K%05d", i)), Int(int64(i%6))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Leaf entries disappear immediately; a key promoted into an interior page
	// falls back to one index rebuild, so delete in several slices.
	for _, r := range [][2]int{{100, 900}, {1200, 1800}, {2000, 2400}} {
		if _, err := db.Exec(fmt.Sprintf("DELETE FROM t WHERE id >= %d AND id < %d", r[0], r[1])); err != nil {
			t.Fatal(err)
		}
	}
	out := runSQLite(t, path, "PRAGMA integrity_check;")
	if !strings.Contains(out, "ok") {
		t.Fatalf("integrity after deletes:\n%s", out)
	}
	for _, sql := range []string{
		"SELECT count(*) FROM t INDEXED BY ia",
		"SELECT count(*) FROM t WHERE a = 7",
		"SELECT count(*) FROM t WHERE lower(b) = 'k00010'",
		"SELECT count(*) FROM t WHERE c > 0",
		"SELECT id,a,b,c FROM t WHERE id >= 2400 ORDER BY id LIMIT 10",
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
	// Reinsert into leaves that are now empty.
	if _, err := db.Exec("INSERT INTO t VALUES (9001,1,'K9001',1),(9002,2,'K9002',0),(9003,3,'K9003',2)"); err != nil {
		t.Fatal(err)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t; SELECT count(*) FROM t WHERE b='K9001';")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "703") || !strings.Contains(out, "1") {
		t.Fatalf("after reinsert:\n%s", out)
	}
	pageBefore := pragmaCount(t, db, "PRAGMA page_count")
	if _, err := db.Exec("DELETE FROM t"); err != nil {
		t.Fatal(err)
	}
	pageAfter := pragmaCount(t, db, "PRAGMA page_count")
	if pageAfter >= pageBefore {
		t.Fatalf("delete-all did not shrink the file: %d -> %d pages", pageBefore, pageAfter)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,1,'one',1),(2,2,'two',2)"); err != nil {
		t.Fatal(err)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t INDEXED BY ib;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2") {
		t.Fatalf("after delete-all:\n%s", out)
	}
}

func pragmaCount(t *testing.T, db *DB, sql string) int64 {
	t.Helper()
	r, err := db.Query(sql)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if !r.Next() {
		t.Fatalf("%s returned no row", sql)
	}
	return r.Values()[0].Int
}
