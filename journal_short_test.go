package sqlite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review finding F6: a crash during the journal write left a short journal, and Open
// then refused the database for good. No database page is written before the journal
// is durable, so such a journal cannot be hot and is discarded.
func TestShortJournalIsDiscarded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "js.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'one')")
	db.Close()

	cases := []struct {
		name  string
		bytes []byte
	}{
		{"header cut short", []byte("SQLite format")},
		{"record cut short", append(journalHeader(journalMagic, 2, 4096), []byte{0, 0, 0, 1, 'x'}...)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			jpath := path + "-journal"
			if err := os.WriteFile(jpath, c.bytes, 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := Open(path)
			if err != nil {
				t.Fatalf("Open with a %s journal: %v", c.name, err)
			}
			if got := trimRows(queryText(t, got, "SELECT count(*) FROM t")); got != "1" {
				t.Errorf("rows = %q, want 1", got)
			}
			got.Close()
			if _, err := os.Stat(jpath); !os.IsNotExist(err) {
				t.Errorf("the rejected journal was not removed (stat error %v)", err)
			}
		})
	}
	// An empty journal is not hot either.
	if err := os.WriteFile(path+"-journal", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if db, err := Open(path); err != nil {
		t.Fatalf("Open with an empty journal: %v", err)
	} else {
		db.Close()
	}
}

// journalHeader builds the 28-byte hot header the engine writes.
func journalHeader(magic uint64, nrec int32, pageSize uint32) []byte {
	h := make([]byte, 512)
	put32 := func(off int, v uint32) {
		h[off] = byte(v >> 24)
		h[off+1] = byte(v >> 16)
		h[off+2] = byte(v >> 8)
		h[off+3] = byte(v)
	}
	for i := 0; i < 8; i++ {
		h[i] = byte(magic >> (56 - 8*i))
	}
	put32(8, uint32(nrec))
	put32(12, 0)
	put32(16, 1)
	put32(20, 512)
	put32(24, pageSize)
	return h
}

// A complete journal prefix still replays, and the cut tail is dropped.
func TestShortJournalReplaysCompletePrefix(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jp.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'one')")
	// A journal holding page 1 of the database, then a cut record.
	page1, err := db.pageView(1)
	if err != nil {
		t.Fatal(err)
	}
	j := journalHeader(journalMagic, 2, 1024)
	j = append(j, 0, 0, 0, 1)
	j = append(j, page1...)
	j = append(j, 0, 0, 0, 2, 0xde, 0xad)
	if err := os.WriteFile(path+"-journal", j, 0o644); err != nil {
		t.Fatal(err)
	}
	db.Close()
	got, err := Open(path)
	if err != nil {
		t.Fatalf("Open with a cut record: %v", err)
	}
	defer got.Close()
	if !strings.Contains(strings.Join(strings.Fields(queryText(t, got, "SELECT group_concat(name) FROM sqlite_master")), ""), "t") {
		t.Errorf("schema after replay: %q", queryText(t, got, "SELECT group_concat(name) FROM sqlite_master"))
	}
}
