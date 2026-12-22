package sqlite

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeleteUpdateAndFreelist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTable("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3000; i++ {
		if err := tx.InsertRowid("t", int64(i), Null(), Text(strings.Repeat("x", i%120)), Int(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 1500; i++ {
		if err := tx.Delete("t", int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1502; i <= 3000; i += 10 {
		if err := tx.Update("t", int64(i), Int(int64(i)), Text("updated"), Int(int64(i)*10)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*),sum(c),min(a),max(a) FROM t; PRAGMA freelist_count;")
	if !strings.Contains(out, "ok") {
		t.Fatalf("integrity:\n%s", out)
	}
	if !strings.Contains(out, "1500|") {
		t.Fatalf("count:\n%s", out)
	}
	if strings.Contains(out, "freelist_count\n0\n") || strings.HasSuffix(strings.TrimSpace(out), "\n0") {
		t.Fatalf("freelist was not used:\n%s", out)
	}
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	if err := db.ScanTable(tab, func(rowid int64, vals []Value) error {
		n++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n != 1500 {
		t.Fatalf("scan rows %d", n)
	}
	// Reuse the free pages and verify the file does not grow by a full page
	// per new row.
	before := filePages(t, path)
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if _, err := tx.Insert("t", Null(), Text("new"), Int(7)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	after := filePages(t, path)
	if after > before+8 {
		t.Fatalf("file grew from %d to %d pages", before, after)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "2500") {
		t.Fatalf("after reuse:\n%s", out)
	}
	if err := db.Delete("t", 999999); !errors.Is(err, ErrNoRow) {
		t.Fatalf("missing row: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func filePages(t *testing.T, path string) int {
	t.Helper()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	return db.FilePages()
}

func TestDeleteInterleavedAndAll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "di.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.CreateTable("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	for i := 1; i <= 2000; i++ {
		if err := tx.InsertRowid("t", int64(i), Null(), Text(strings.Repeat("y", i%80))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.Begin()
	for i := 1; i <= 2000; i += 2 {
		if err := tx.Delete("t", int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*),min(a),max(a) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1000|2|2000") {
		t.Fatalf("interleaved:\n%s", out)
	}
	tx, _ = db.Begin()
	for i := 2; i <= 2000; i += 2 {
		if err := tx.Delete("t", int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "0") {
		t.Fatalf("all deleted:\n%s", out)
	}
	tx, _ = db.Begin()
	for i := 0; i < 50; i++ {
		if _, err := tx.Insert("t", Null(), Text("after")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "50") {
		t.Fatalf("after reinsert:\n%s", out)
	}
}
