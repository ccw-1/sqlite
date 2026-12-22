package sqlite

import (
	"os"
	"path/filepath"
	"testing"
)

func clearWALIndexCache() {
	walIndexMu.Lock()
	walIndexes = make(map[string]walIndex)
	walIndexMu.Unlock()
}

func readWALFrames(t *testing.T, path string) *walLog {
	t.Helper()
	w, ok, err := readWAL(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || w == nil {
		t.Fatal("no WAL")
	}
	return w
}

func TestWALIndexFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "w.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA journal_mode=wal; CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 40; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?)", i, "value"); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove(walIdxPath(path))
	clearWALIndexCache()
	first := readWALFrames(t, path)
	if first.parsedFrames == 0 {
		t.Fatal("the first read should parse frames")
	}
	frames := first.parsedFrames
	first.close()
	if _, err := os.Stat(walIdxPath(path)); err != nil {
		t.Fatalf("sidecar: %v", err)
	}

	// A fresh read uses the sidecar and parses nothing new.
	clearWALIndexCache()
	second := readWALFrames(t, path)
	if second.parsedFrames != 0 {
		t.Fatalf("sidecar not used: parsed %d frames", second.parsedFrames)
	}
	if second.nPage == 0 {
		t.Fatal("sidecar lost the page count")
	}
	second.close()

	// New commits are parsed incrementally. A writer in this process refreshes
	// the sidecar itself, so restore the older copy to model another process
	// that has not caught up yet.
	saved, err := os.ReadFile(walIdxPath(path))
	if err != nil {
		t.Fatal(err)
	}
	for i := 41; i <= 50; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?)", i, "more"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(walIdxPath(path), saved, 0o644); err != nil {
		t.Fatal(err)
	}
	clearWALIndexCache()
	third := readWALFrames(t, path)
	if third.parsedFrames == 0 || third.parsedFrames >= frames {
		t.Fatalf("expected an incremental parse, got %d of %d frames", third.parsedFrames, frames)
	}
	third.close()

	rows, err := db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := rowsText(collect(t, rows)); got != "50\n" {
		t.Fatalf("count: %q", got)
	}
}

func TestWALIndexFileCorrupt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=wal; CREATE TABLE t(a INT)"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if _, err := db.Exec("INSERT INTO t VALUES(1)"); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	clearWALIndexCache()
	w := readWALFrames(t, path)
	w.close()
	// Damage the checksummed body.
	raw, err := os.ReadFile(walIdxPath(path))
	if err != nil {
		t.Fatal(err)
	}
	raw[walIdxHdrSize] ^= 0xff
	if err := os.WriteFile(walIdxPath(path), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	clearWALIndexCache()
	w2 := readWALFrames(t, path)
	if w2.parsedFrames == 0 {
		t.Fatal("a corrupt sidecar should be ignored")
	}
	if w2.nPage == 0 {
		t.Fatal("no page count after recovery")
	}
	w2.close()
	clearWALIndexCache()
	w3 := readWALFrames(t, path)
	if w3.parsedFrames != 0 {
		t.Fatal("the sidecar was not rewritten")
	}
	w3.close()
}

func TestWALIndexFileCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=wal; CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 20; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?)", i, "v"); err != nil {
			t.Fatal(err)
		}
	}
	clearWALIndexCache()
	readWALFrames(t, path).close()
	if err := db.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(walIdxPath(path)); err == nil {
		t.Log("sidecar survived the checkpoint, it must be validated by the log")
	}
	// More writes after the checkpoint, then a fresh read.
	for i := 21; i <= 30; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?)", i, "w"); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	clearWALIndexCache()
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT count(*), sum(a) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := rowsText(collect(t, rows)); got != "30|465\n" {
		t.Fatalf("after checkpoint: %q", got)
	}
}

// BenchmarkWALIndexSidecar measures reading a log that a fresh connection has
// already indexed, compared with rebuilding the map from every frame.
func BenchmarkWALIndexSidecar(b *testing.B) {
	path := filepath.Join(b.TempDir(), "b.db")
	db, err := Create(path, Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA journal_mode=wal; CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		b.Fatal(err)
	}
	tx, _ := db.Begin()
	for i := 0; i < 20000; i++ {
		if _, err := tx.Exec("INSERT INTO t VALUES(NULL,'value')"); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.Run("sidecar", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			clearWALIndexCache()
			w, ok, err := readWAL(path, 0)
			if err != nil || !ok || w == nil {
				b.Fatal(err)
			}
			w.close()
		}
	})
	b.Run("full", func(b *testing.B) {
		os.Remove(walIdxPath(path))
		for i := 0; i < b.N; i++ {
			os.Remove(walIdxPath(path))
			clearWALIndexCache()
			w, ok, err := readWAL(path, 0)
			if err != nil || !ok || w == nil {
				b.Fatal(err)
			}
			w.close()
		}
	})
}
