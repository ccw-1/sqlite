package sqlite

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// TestWALIndexUpdateAppendsFrames checks that a region can follow a growing WAL without touching
// the read marks or the checkpoint block: new frames go into the page map and hash, the header
// advances, and a reader pinned at the old mxFrame keeps its mark.
func TestWALIndexUpdateAppendsFrames(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "u.db")
	db, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pageSize := db.pageSize
	noSync(t, db)
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'a'),(2,'b')")
	readWAL := func() []byte {
		t.Helper()
		b, err := os.ReadFile(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	first := readWAL()
	h1, f1, err := walIndexForWAL(first, pageSize)
	if err != nil {
		t.Fatal(err)
	}
	region, err := buildWALIndex(h1, f1)
	if err != nil {
		t.Fatal(err)
	}
	// A reader pins the first state.
	oldMark := binary.NativeEndian.Uint32(region[104:108])
	if oldMark != h1.MXFrame {
		t.Fatalf("aReadMark[1]=%d, want %d", oldMark, h1.MXFrame)
	}

	mustExecT(t, db, "INSERT INTO t VALUES(3,'c'),(4,'d')")
	full := readWAL()
	h2, f2, err := walIndexForWAL(full, pageSize)
	if err != nil {
		t.Fatal(err)
	}
	if h2.MXFrame <= h1.MXFrame {
		t.Fatalf("the log did not grow: %d -> %d", h1.MXFrame, h2.MXFrame)
	}
	updated, err := updateWALIndex(region, full, pageSize)
	if err != nil {
		t.Fatal(err)
	}
	// The read mark and checkpoint block are untouched.
	if got := binary.NativeEndian.Uint32(updated[104:108]); got != oldMark {
		t.Fatalf("the read mark moved from %d to %d", oldMark, got)
	}
	if !bytes.Equal(updated[96:136], region[96:136]) {
		t.Fatal("the checkpoint block changed")
	}
	hdr, pages, err := parseWALIndex(updated)
	if err != nil {
		t.Fatal(err)
	}
	if hdr.MXFrame != h2.MXFrame || hdr.NPage != h2.NPage {
		t.Fatalf("header mxFrame=%d nPage=%d, want %d %d", hdr.MXFrame, hdr.NPage, h2.MXFrame, h2.NPage)
	}
	for f := uint32(1); f <= h2.MXFrame; f++ {
		if pages[f] != f2[f] {
			t.Fatalf("frame %d maps to page %d, want %d", f, pages[f], f2[f])
		}
	}
	// The page map and hash match a freshly built region; only the checkpoint block differs.
	h2.Change = h1.Change + 1
	fresh, err := buildWALIndex(h2, f2)
	if err != nil {
		t.Fatal(err)
	}
	for _, span := range [][2]int{{0, 40}, {48, 96}, {136, len(fresh)}} {
		for i := span[0]; i < span[1] && i < len(updated); i++ {
			if updated[i] != fresh[i] {
				t.Fatalf("byte %d differs from a fresh region", i)
			}
		}
	}
	// Updating again is a no-op.
	again, err := updateWALIndex(updated, full, pageSize)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again, updated) {
		t.Fatal("a second update changed the region")
	}
}
