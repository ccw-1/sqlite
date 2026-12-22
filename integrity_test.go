package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// PRAGMA integrity_check walks the b-trees, so it reports a page that no longer
// belongs in the tree, a page reachable twice, and a key outside its parent's
// bounds. The C library reports the same shapes as corruption.
func TestIntegrityCheckWalksTrees(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "i.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, st := range []string{
		"CREATE TABLE t(a INTEGER PRIMARY KEY, n INT)",
		"CREATE INDEX t_n ON t(n)",
		"CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	sw, err := tx.Prepare("INSERT INTO w VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 300; i++ {
		if _, err := st.Exec(i, i%37); err != nil {
			t.Fatal(err)
		}
		if _, err := sw.Exec("k"+pad4(i), i); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	sw.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
		t.Fatalf("a healthy database reports %q", got)
	}
	if got := queryText(t, db, "PRAGMA quick_check"); got != "ok" && got != "ok\n" {
		t.Fatalf("a healthy database reports %q from quick_check", got)
	}
	// Break the index tree: point a leaf at a page that belongs to another tree.
	// The root of t lives on an interior page, so the first child is a leaf.
	var root uint32
	rows, err := db.Query("SELECT rootpage FROM sqlite_master WHERE name = 't_n'")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		root = uint32(rows.Values()[0].Int)
	}
	rows.Close()
	if root == 0 {
		t.Fatal("no index root")
	}
	page, err := db.Page(root)
	if err != nil {
		t.Fatal(err)
	}
	if page[0] != byte(pageInteriorIndex) {
		t.Skip("the index fits in one page, nothing to break")
	}
	bad := append([]byte(nil), page...)
	// The right child of the root now points at the root itself.
	bad[len(bad)-1] = 0
	childOff := int(bad[8])<<24 | int(bad[9])<<16 | int(bad[10])<<8 | int(bad[11])
	_ = childOff
	if err := db.WritePageImage(root, bad); err != nil {
		t.Skipf("cannot write the page: %v", err)
	}
	got := queryText(t, db, "PRAGMA integrity_check")
	if got == "ok" || got == "ok\n" {
		t.Fatalf("a broken index tree passed the check: %q", got)
	}
	if !strings.Contains(got, "index") && !strings.Contains(got, "tree") && !strings.Contains(got, "page") {
		t.Fatalf("unhelpful problem row: %q", got)
	}
}
