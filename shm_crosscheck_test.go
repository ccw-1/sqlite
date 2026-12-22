package sqlite

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestSHMPageMapMatchesWAL writes a WAL database with this engine, lets the C library build its
// -shm for that log, and checks the region against the frames the file actually holds. The page
// map is the same information this engine's reader derives by parsing the log, so a disagreement
// would mean either the reader or the writer is wrong about the format.
func TestSHMPageMapMatchesWAL(t *testing.T) {
	probe := buildSHMProbe(t)
	if probe == "" {
		t.Skip("no C compiler or SQLite source tree to build the probe")
	}
	path := filepath.Join(t.TempDir(), "cross.db")
	db, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	pageSize := db.pageSize
	noSync(t, db)
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'a'),(2,'b'),(3,'c')")
	mustExecT(t, db, "UPDATE t SET b='d' WHERE a=2")
	mustExecT(t, db, "DELETE FROM t WHERE a=3")
	mustExecT(t, db, "INSERT INTO t VALUES(4,'e')")
	// The last close checkpoints and removes the log, so work on a copy taken while the WAL
	// still exists. The copy is stable: no transaction is open.
	snap := filepath.Join(t.TempDir(), "snap.db")
	copyFile := func(from, to string) {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(path, snap)
	copyFile(path+"-wal", snap+"-wal")
	// The probe checkpoints and removes the log when it closes, so the log is read from a second
	// copy that the C library never touches.
	walCopy := filepath.Join(t.TempDir(), "walcopy.db")
	copyFile(path, walCopy)
	copyFile(path+"-wal", walCopy+"-wal")
	db.Close()

	out := filepath.Join(t.TempDir(), "cross.shm")
	if b, err := exec.Command(probe, snap, out, "keep").CombinedOutput(); err != nil {
		t.Fatalf("probe: %v\n%s", err, b)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	hdr, pages, err := parseWALIndex(raw)
	if err != nil {
		t.Fatalf("parseWALIndex: %v", err)
	}
	wal, err := os.ReadFile(walCopy + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	frameSize := int64(24 + pageSize)
	// Every frame the C library indexed names the page recorded in the WAL frame header.
	for frame := uint32(1); frame <= hdr.MXFrame; frame++ {
		off := int64(32) + int64(frame-1)*frameSize
		if off+24 > int64(len(wal)) {
			t.Fatalf("frame %d is past the end of the log", frame)
		}
		pgno := binary.BigEndian.Uint32(wal[off : off+4])
		if pages[frame] != pgno {
			t.Fatalf("frame %d: -shm says page %d, the log says %d", frame, pages[frame], pgno)
		}
	}
	// And this engine's WAL reader, which parses the log itself, agrees about the newest frame of
	// every page.
	log, ok, err := readWAL(walCopy, pageSize)
	if err != nil || !ok {
		t.Fatalf("readWAL: ok=%v err=%v", ok, err)
	}
	defer log.close()
	for pgno, off := range log.pages {
		frame := uint32((off-32)/frameSize) + 1
		if pages[frame] != pgno {
			t.Fatalf("page %d: the log maps it at frame %d, -shm says page %d",
				pgno, frame, pages[frame])
		}
	}
}
