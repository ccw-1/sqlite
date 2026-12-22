package sqlite

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The freelist checks of PRAGMA integrity_check: a header count that does not match the
// chain, a trunk outside the file, a duplicate free page and a page that is both free and
// reachable from a tree are all reported.
func TestIntegrityFreelist(t *testing.T) {
	build := func(t *testing.T) (*DB, string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "fl.db")
		db, err := Create(path, Options{PageSize: 1024})
		if err != nil {
			t.Fatal(err)
		}
		mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 400; i++ {
			if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?)", int64(i), "value "+strings.Repeat("x", 40)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		// Delete a middle block: the freed pages stay on the freelist instead of being the
		// tail the commit drops.
		if _, err := db.Exec("DELETE FROM t WHERE a BETWEEN 50 AND 350"); err != nil {
			t.Fatal(err)
		}
		return db, path
	}
	// patchFile writes four big-endian bytes into the closed database file, which is the
	// only way to corrupt the header without the engine rewriting it from its own fields.
	patchFile := func(t *testing.T, db *DB, path string, at int, v uint32) {
		t.Helper()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], v)
		if _, err := f.WriteAt(b[:], int64(at)); err != nil {
			t.Fatal(err)
		}
	}
	openOnly := func(t *testing.T, path string) *DB {
		t.Helper()
		fresh, err := Open(path)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		return fresh
	}
	t.Run("count", func(t *testing.T) {
		db, path := build(t)
		defer db.Close()
		if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
			t.Fatalf("a fresh file reports %q", got)
		}

		want := db.hdr.FreelistPages
		if want == 0 {
			t.Skip("the freelist is empty")
		}
		patchFile(t, db, path, 36, want+3)
		db = openOnly(t, path)
		defer db.Close()
		got := trimRows(queryText(t, db, "PRAGMA integrity_check"))
		if !strings.Contains(got, "the header says") {
			t.Fatalf("a wrong freelist count reported %q", got)
		}
	})
	t.Run("trunk outside the file", func(t *testing.T) {
		db, path := build(t)
		defer db.Close()
		if db.hdr.FreelistTrunk == 0 {
			t.Skip("the freelist is empty")
		}
		filePages := uint32(db.filePages)
		patchFile(t, db, path, 32, filePages+50)
		db = openOnly(t, path)
		defer db.Close()
		got := trimRows(queryText(t, db, "PRAGMA integrity_check"))
		if !strings.Contains(got, "outside the file") {
			t.Fatalf("a trunk beyond the file reported %q", got)
		}
	})
	t.Run("duplicate free page", func(t *testing.T) {
		db, path := build(t)
		defer db.Close()
		trunk := db.hdr.FreelistTrunk
		if trunk == 0 {
			t.Skip("the freelist is empty")
		}
		page, err := db.pageView(trunk)
		if err != nil {
			t.Fatal(err)
		}
		buf := append([]byte(nil), page...)
		n := binary.BigEndian.Uint32(buf[4:8])
		if n < 2 {
			t.Skip("the freelist has a single entry")
		}
		first := binary.BigEndian.Uint32(buf[8:12])
		binary.BigEndian.PutUint32(buf[12:16], first)
		if err := db.WritePageImage(trunk, buf); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db = openOnly(t, path)
		defer db.Close()
		got := trimRows(queryText(t, db, "PRAGMA integrity_check"))
		if !strings.Contains(got, "appears twice") {
			t.Fatalf("a duplicated free page reported %q", got)
		}
	})
	t.Run("free page in a tree", func(t *testing.T) {
		db, path := build(t)
		defer db.Close()
		// Point the freelist trunk's first entry at the table's root page.
		tab, err := db.Table("t")
		if err != nil {
			t.Fatal(err)
		}
		trunk := db.hdr.FreelistTrunk
		if trunk == 0 {
			t.Skip("the freelist is empty")
		}
		page, err := db.pageView(trunk)
		if err != nil {
			t.Fatal(err)
		}
		buf := append([]byte(nil), page...)
		binary.BigEndian.PutUint32(buf[8:12], tab.RootPage)
		if err := db.WritePageImage(trunk, buf); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db = openOnly(t, path)
		defer db.Close()
		got := trimRows(queryText(t, db, "PRAGMA integrity_check"))
		if !strings.Contains(got, "both in the freelist and in a tree") {
			t.Fatalf("a tree page in the freelist reported %q", got)
		}
	})
}
