package sqlite

import (
	"path/filepath"
	"testing"
)

// TestWALSecondHandleKeepsForeignFrames opens two handles on one write-ahead-log database.
// The second reads first, so its view of the log is as old as that read; the first then
// commits a row. The second's next write starts at the offset its own view remembers, so a
// writer that trusted that offset would truncate the first handle's committed frames.
func TestWALSecondHandleKeepsForeignFrames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "two.db")
	a, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	noSync(t, a)
	mustExecT(t, a, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)")
	mustExecT(t, a, "INSERT INTO t VALUES(1, 'one')")

	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	noSync(t, b)
	// b reads, which fixes the log offset b remembers.
	if got := queryText(t, b, "SELECT count(*) FROM t"); got != "1" {
		t.Fatalf("b sees %q rows, want 1", got)
	}
	// a commits another row after b's view.
	mustExecT(t, a, "INSERT INTO t VALUES(2, 'two')")
	// b writes; its transaction must not truncate a's frames.
	mustExecT(t, b, "INSERT INTO t VALUES(3, 'three')")

	for name, db := range map[string]*DB{"a": a, "b": b} {
		if got := queryText(t, db, "SELECT group_concat(id, ',') FROM (SELECT id FROM t ORDER BY id)"); got != "1,2,3" {
			t.Errorf("handle %s sees %q, want 1,2,3", name, got)
		}
	}
	// And the file on disk, read by a fresh handle.
	c, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got := queryText(t, c, "SELECT group_concat(id, ',') FROM (SELECT id FROM t ORDER BY id)"); got != "1,2,3" {
		t.Errorf("fresh handle sees %q, want 1,2,3", got)
	}
}
