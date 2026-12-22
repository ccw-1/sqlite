package sqlite

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Two engines take turns writing the same write-ahead log, each checkpointing it in
// turn, and after every round both must read the same rows with an ok integrity
// check. This is the interop test for the checkpoint the engine writes: a
// checkpoint leaves a zero length log with the file still in WAL mode, and the C
// library has to accept that, and we have to accept the log the C library leaves.
func TestWALAlternateWritersAndCheckpoints(t *testing.T) {
	rounds := 40
	if v := os.Getenv("WAL_ROUNDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			rounds = n
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "alt.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "PRAGMA journal_mode=wal")
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)")
	mustExecT(t, db, "CREATE INDEX tc ON t(c)")
	db.Close()

	probe := func() (ours, theirs string) {
		d, err := Open(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer d.Close()
		q := "SELECT count(*), sum(c), sum(length(b)) FROM t"
		rows, err := d.Query(q)
		if err != nil {
			t.Fatalf("our query: %v", err)
		}
		ours = strings.TrimSpace(rowsTextSQLite(collect(t, rows))) + "|" + queryText(t, d, "PRAGMA integrity_check")
		mode := queryText(t, d, "PRAGMA journal_mode")
		if mode != "wal" {
			t.Fatalf("our journal_mode = %q", mode)
		}
		theirs = strings.TrimSpace(runSQLite(t, path, q+";"))
		theirs += "|" + strings.TrimSpace(runSQLite(t, path, "PRAGMA integrity_check;"))
		return ours, theirs
	}

	for i := 0; i < rounds; i++ {
		var stmt string
		if i%2 == 0 {
			stmt = "INSERT INTO t(b, c) VALUES('ours', " + strconv.Itoa(i) + ")"
		} else {
			stmt = "INSERT INTO t(b, c) VALUES('theirs', " + strconv.Itoa(-i) + ")"
		}
		if i%2 == 0 {
			d, err := Open(path)
			if err != nil {
				t.Fatalf("round %d open: %v", i, err)
			}
			if _, err := d.Exec(stmt); err != nil {
				d.Close()
				t.Fatalf("round %d ours: %s: %v", i, stmt, err)
			}
			// Our checkpoint every third round.
			if i%3 == 0 {
				if got := queryText(t, d, "PRAGMA wal_checkpoint(TRUNCATE)"); !strings.HasPrefix(got, "0|") {
					d.Close()
					t.Fatalf("round %d our checkpoint = %q", i, got)
				}
			}
			if err := d.Close(); err != nil {
				t.Fatalf("round %d close: %v", i, err)
			}
		} else {
			if _, cerr := runSQLiteOrError(t, path, stmt+";"); cerr != "" {
				t.Fatalf("round %d C: %s: %s", i, stmt, cerr)
			}
			// The C library checkpoints every third round too.
			if i%3 == 1 {
				out := runSQLite(t, path, "PRAGMA wal_checkpoint(TRUNCATE);")
				if out == "" {
					t.Fatalf("round %d C checkpoint printed nothing", i)
				}
			}
		}
		ours, theirs := probe()
		if ours != theirs {
			t.Fatalf("round %d after %s:\n ours: %s\n C:    %s", i, stmt, ours, theirs)
		}
	}
	// Both engines agree on the final state, and the log is left in a state C can
	// keep writing.
	if _, cerr := runSQLiteOrError(t, path, "INSERT INTO t(b, c) VALUES('after', 99);"); cerr != "" {
		t.Fatalf("C after the loop: %s", cerr)
	}
	ours, theirs := probe()
	if ours != theirs {
		t.Fatalf("final:\n ours: %s\n C:    %s", ours, theirs)
	}
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got := queryText(t, d, "SELECT count(*) FROM t"); got != strconv.Itoa(rounds+1) {
		t.Fatalf("final count = %q", got)
	}
}
