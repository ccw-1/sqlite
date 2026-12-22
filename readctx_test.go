package sqlite

import (
	"path/filepath"
	"testing"
)

// TestReadCtxKeepsAPinnedScanStable requires a cursor opened under a read context to keep
// reading the state it started in while a commit rewrites pages underneath it. That is what
// a streamed result set needs: the pages a commit overwrites are recorded in the generation
// the read context pinned.
func TestReadCtxKeepsAPinnedScanStable(t *testing.T) {
	for _, mode := range []string{"delete", "wal"} {
		t.Run(mode, func(t *testing.T) {
			db, err := Create(filepath.Join(t.TempDir(), "rc.db"), Options{PageSize: 1024})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("PRAGMA journal_mode=" + mode); err != nil {
				t.Fatal(err)
			}
			mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= 200; i++ {
				if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?)", int64(i), "before"); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			tab, err := db.Table("t")
			if err != nil {
				t.Fatal(err)
			}
			// Pin, then read only the first row through the cursor.
			rc := db.pinRead()
			defer rc.release()
			cur, err := db.newTableCursorIn(tab.RootPage, rc)
			if err != nil {
				t.Fatal(err)
			}
			rowid, payload, err := cur.Next()
			if err != nil || rowid != 1 {
				t.Fatalf("first row: %d %v", rowid, err)
			}
			vals, err := DecodeRecord(payload)
			if err != nil {
				t.Fatal(err)
			}
			if funcBytesText(vals[1]) != "before" {
				t.Fatalf("first row text = %q", funcBytesText(vals[1]))
			}
			// A commit rewrites every row after the cursor has started.
			mustExecT(t, db, "UPDATE t SET b = 'after'")
			// The cursor keeps walking the state it pinned: every remaining row says "before".
			n := 1
			for {
				_, payload, err := cur.Next()
				if err != nil {
					break
				}
				vals, derr := DecodeRecord(payload)
				if derr != nil {
					t.Fatal(derr)
				}
				if got := funcBytesText(vals[1]); got != "before" {
					t.Fatalf("row %d after the commit reads %q", n+1, got)
				}
				n++
			}
			if n != 200 {
				t.Fatalf("the pinned scan saw %d rows, want 200", n)
			}
			// A new scan sees the committed state.
			if got := trimRows(queryText(t, db, "SELECT count(*) FROM t WHERE b = 'after'")); got != "200" {
				t.Fatalf("after the commit: %q rows say after", got)
			}
			if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
				t.Fatalf("integrity_check = %q", got)
			}
		})
	}
}

// TestReadCtxRefusesPagesPastItsPin requires a read context to see the page count of the state
// it pinned, so a scan cannot be handed a page that a commit appended.
func TestReadCtxRefusesPagesPastItsPin(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "rcp.db"), Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'x')")
	rc := db.pinRead()
	defer rc.release()
	before := rc.pages
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 2; i <= 400; i++ {
		if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?)", int64(i), "y"); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if db.filePages <= before {
		t.Skip("the file did not grow")
	}
	if _, err := rc.pageView(uint32(db.filePages)); err == nil {
		t.Fatalf("the pinned context read a page past its %d page pin", before)
	}
}
