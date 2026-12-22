package sqlite

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// buildSHMProbe compiles testdata/shmprobe.c against the amalgamation, like buildWALHolder.
func buildSHMProbe(t *testing.T) string {
	t.Helper()
	src := os.Getenv("SQLITE_SRC")
	if src == "" {
		home, err := homeDir()
		if err != nil {
			return ""
		}
		src = filepath.Join(home, "sqlite-src-3540100")
	}
	if _, err := os.Stat(filepath.Join(src, "sqlite3.c")); err != nil {
		return ""
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		return ""
	}
	info, err := os.Stat("testdata/shmprobe.c")
	if err != nil {
		return ""
	}
	name := "shmprobe-" + strconv.FormatInt(info.ModTime().UnixNano(), 36) + "-" +
		strconv.FormatInt(fileSize(filepath.Join(src, "sqlite3.c")), 36)
	out := filepath.Join(os.TempDir(), name)
	if st, err := os.Stat(out); err == nil && st.Size() > 0 {
		return out
	}
	tmp := out + ".tmp" + strconv.Itoa(os.Getpid())
	cmd := exec.Command(cc, "-O1", "-I"+src, "-o", tmp, "testdata/shmprobe.c",
		filepath.Join(src, "sqlite3.c"), "-lpthread", "-ldl", "-lm")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Logf("not building the shm probe: %v\n%s", err, b)
		return ""
	}
	if err := os.Rename(tmp, out); err != nil {
		return ""
	}
	return out
}

// TestSHMRegionLayout reads the -shm region the C library publishes for a live WAL database and
// checks the documented layout. The region is a memory-mapped structure, so its integers are
// native-endian, which is the fact a raw read got wrong before this fixture existed.
func TestSHMRegionLayout(t *testing.T) {
	probe := buildSHMProbe(t)
	if probe == "" {
		t.Skip("no C compiler or SQLite source tree to build the probe")
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "shm.db")
	out := filepath.Join(dir, "shm.bin")
	if b, err := exec.Command(probe, db, out).CombinedOutput(); err != nil {
		t.Fatalf("probe: %v\n%s", err, b)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 32768 {
		t.Fatalf("region is %d bytes, want at least 32768", len(raw))
	}
	le := binary.LittleEndian
	u32 := func(off int) uint32 { return le.Uint32(raw[off : off+4]) }
	if got := u32(0); got != 3007000 {
		t.Fatalf("iVersion %d, want 3007000", got)
	}
	mxFrame := u32(16)
	if mxFrame < 1 || mxFrame > 1000 {
		t.Fatalf("mxFrame %d, want a small positive frame count", mxFrame)
	}
	// The second copy of the header is identical.
	for i := 0; i < 12; i++ {
		if u32(i*4) != u32(48+i*4) {
			t.Fatalf("header word %d differs from its copy", i)
		}
	}
	// nPage is the size of the database in pages, two for this schema.
	if got := u32(20); got == 0 || got > 1000 {
		t.Fatalf("nPage %d, want a small positive page count", got)
	}
	// aReadMark starts after nBackfill: offset 96 is nBackfill, marks are at 100, and the lock
	// bytes follow at 120. A mark is either a frame number or 0xffffffff (READMARK_NOT_USED).
	for i := 0; i < 8; i++ {
		m := u32(100 + 4*i)
		if i >= 5 {
			break // WAL_NREADER is 5
		}
		if m != 0xffffffff && m > mxFrame {
			t.Fatalf("read mark %d = %d, past mxFrame %d", i, m, mxFrame)
		}
	}
	// The first wal-index page holds the header, the page map (u32 page numbers from offset 136)
	// and then 8192 16-bit hash slots at offset 16384. A hash slot holds a frame offset from the
	// first frame this hash block indexes; the page number lives at aPgno[slot].
	if got := u32(136); got != 1 {
		t.Fatalf("aPgno[0] = %d, want page 1", got)
	}
	const aHash = 16384
	used := 0
	for i := 0; i < 8192; i++ {
		slot := le.Uint16(raw[aHash+2*i : aHash+2*i+2])
		if slot == 0 {
			continue
		}
		if uint32(slot) > mxFrame {
			t.Fatalf("hash slot %d points at frame %d, past mxFrame %d", i, slot, mxFrame)
		}
		// A slot holds a frame number; the page map is indexed from zero, so frame N
		// reads aPgno[N-1].
		pgno := u32(136 + 4*(int(slot)-1))
		if pgno == 0 || pgno > 1000 {
			t.Fatalf("hash slot %d names page %d", i, pgno)
		}
		used++
	}
	if used == 0 {
		t.Fatal("the hash table has no entries")
	}
	t.Logf("iVersion=%d mxFrame=%d nPage=%d hashEntries=%d", u32(0), mxFrame, u32(20), used)

	// The reader validates the same region and recovers its frame-to-page map.
	hdr, pages, err := parseWALIndex(raw)
	if err != nil {
		t.Fatalf("parseWALIndex: %v", err)
	}
	if hdr.Version != 3007000 || hdr.MXFrame != mxFrame || hdr.PageSize != 4096 {
		t.Fatalf("header %+v", hdr)
	}
	if pages[1] != 1 || pages[2] != 2 || pages[3] != 2 {
		t.Fatalf("frame pages %v, want 1->1, 2->2, 3->2", pages)
	}
	// A region whose header copies disagree, or whose checksum is wrong, is refused.
	bad := append([]byte(nil), raw...)
	bad[0] ^= 0xff
	if _, _, err := parseWALIndex(bad); err == nil {
		t.Fatal("a region with two different header copies was accepted")
	}
	bad = append([]byte(nil), raw...)
	bad[0] ^= 0xff
	bad[48] ^= 0xff
	if _, _, err := parseWALIndex(bad); err == nil {
		t.Fatal("a region with a bad header checksum was accepted")
	}
	if _, _, err := parseWALIndex(raw[:100]); err == nil {
		t.Fatal("a truncated region was accepted")
	}

	// A region rebuilt from that header and map matches the C library's bytes wherever the reader
	// state is not involved: both header copies and the page map and hash. The read marks, the lock
	// bytes and the checkpoint counters are connection state and are left out.
	built, err := buildWALIndex(hdr, pages)
	if err != nil {
		t.Fatalf("buildWALIndex: %v", err)
	}
	if len(built) < 32768 {
		t.Fatalf("built region is %d bytes", len(built))
	}
	for _, span := range [][2]int{{0, 96}, {136, 32768}} {
		for i := span[0]; i < span[1]; i++ {
			if built[i] != raw[i] {
				t.Fatalf("byte %d differs: built %02x, C %02x", i, built[i], raw[i])
			}
		}
	}
}
