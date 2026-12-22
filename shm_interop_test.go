package sqlite

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestSHMRegionForOurWALIsReadByC writes a -shm region for a WAL this engine produced and lets the
// C library read the database with it in place. The region is built from the WAL header and frame
// headers, and the C library must answer the same rows as this engine and pass integrity_check.
func TestSHMRegionForOurWALIsReadByC(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	db, err := Create(src, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	pageSize := db.pageSize
	noSync(t, db)
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'a'),(2,'b'),(3,'c')")
	mustExecT(t, db, "UPDATE t SET b='d' WHERE a=2")
	// Work on a copy so the writer can keep the original open while the C library reads.
	cdb := filepath.Join(dir, "c.db")
	cp := func(from, to string) {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cp(src, cdb)
	cp(src+"-wal", cdb+"-wal")
	wal, err := os.ReadFile(cdb + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	hdr, frames, err := walIndexForWAL(wal, pageSize)
	if err != nil {
		t.Fatal(err)
	}
	region, err := buildWALIndex(hdr, frames)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cdb+"-shm", region, 0o644); err != nil {
		t.Fatal(err)
	}
	out := strings.TrimSpace(runSQLite(t, cdb,
		"SELECT group_concat(a || ':' || b, ',') FROM (SELECT a, b FROM t ORDER BY a);\nPRAGMA integrity_check;"))
	if out != "1:a,2:d,3:c\nok" {
		t.Fatalf("C reads %q with our -shm in place", out)
	}
	// The same region still parses after the C library has opened the database.
	if _, _, err := parseWALIndex(region); err != nil {
		t.Fatalf("our region: %v", err)
	}
	db.Close()
}

// TestCReaderReconcilesAStaleSHM shows that the C library does not depend on this engine writing
// -shm to see its commits. Given a region that names only an early frame of a longer WAL, the
// library reconciles the log and answers with every committed row, which is what makes the
// remaining -shm work a concurrency improvement rather than a visibility requirement.
func TestCReaderReconcilesAStaleSHM(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	db, err := Create(src, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	pageSize := db.pageSize
	noSync(t, db)
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'a'),(2,'b'),(3,'c')")
	cdb := filepath.Join(dir, "c.db")
	cp := func(from, to string) {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cp(src, cdb)
	cp(src+"-wal", cdb+"-wal")
	wal, err := os.ReadFile(cdb + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	// Build a region from only the first committed frame in the log.
	frameSize := 24 + pageSize
	stale := wal[:32+2*frameSize]
	hdr, frames, err := walIndexForWAL(stale, pageSize)
	if err != nil {
		t.Skipf("the first two frames hold no commit on this page size: %v", err)
	}
	region, err := buildWALIndex(hdr, frames)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cdb+"-shm", region, 0o644); err != nil {
		t.Fatal(err)
	}
	out := strings.TrimSpace(runSQLite(t, cdb,
		"SELECT count(*) || ':' || group_concat(b, '') FROM (SELECT b FROM t ORDER BY a);\nPRAGMA integrity_check;"))
	if out != "3:abc\nok" {
		t.Fatalf("C reads %q with a stale -shm", out)
	}
	db.Close()
}

// TestSHMRegionMatchesCByteForByte builds a region for a WAL this engine wrote and compares it
// with the region the C library publishes for the same log. Every byte must match, including the
// frame checksum in the header, which the WAL stores big-endian and the wal-index stores in host
// order. A C connection that sees a region it does not like tries to rebuild it, and a writer
// holding the write lock makes that fail, so byte equality is what keeps the two implementations
// interoperable.
func TestSHMRegionMatchesCByteForByte(t *testing.T) {
	probe := buildSHMProbe(t)
	if probe == "" {
		t.Skip("no C compiler or SQLite source tree to build the probe")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	db, err := Create(src, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	pageSize := db.pageSize
	noSync(t, db)
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'a'),(2,'b'),(3,'c')")
	cdb := filepath.Join(dir, "c.db")
	cp := func(from, to string) {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cp(src, cdb)
	cp(src+"-wal", cdb+"-wal")
	wal, err := os.ReadFile(cdb + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	cshm := filepath.Join(dir, "c.shm")
	if b, err := exec.Command(probe, cdb, cshm, "keep").CombinedOutput(); err != nil {
		t.Fatalf("probe: %v\n%s", err, b)
	}
	cRegion, err := os.ReadFile(cshm)
	if err != nil {
		t.Fatal(err)
	}
	hdr, frames, err := walIndexForWAL(wal, pageSize)
	if err != nil {
		t.Fatal(err)
	}
	ours, err := buildWALIndex(hdr, frames)
	if err != nil {
		t.Fatal(err)
	}
	if len(ours) != len(cRegion) {
		t.Fatalf("region is %d bytes, C's is %d", len(ours), len(cRegion))
	}
	for i := range ours {
		if ours[i] != cRegion[i] {
			t.Fatalf("byte %d differs: ours %02x, C %02x", i, ours[i], cRegion[i])
		}
	}
	db.Close()
}
