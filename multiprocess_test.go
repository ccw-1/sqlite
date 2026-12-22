package sqlite

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Two processes inserting into one file lose nothing and leave it sound, and a third process
// reading while they write sees only committed rows.
func TestMultiProcessWriters(t *testing.T) {
	if os.Getenv("SQLITE_WRITER_DB") != "" {
		writerChild(t)
		return
	}
	for _, wal := range []bool{false, true} {
		name := "rollback"
		if wal {
			name = "wal"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "mp.db")
			db, err := Create(path, Options{PageSize: 1024})
			if err != nil {
				t.Fatal(err)
			}
			mustExecT(t, db, "CREATE TABLE t(id INTEGER PRIMARY KEY, who INT, body TEXT)")
			if wal {
				mustExecT(t, db, "PRAGMA journal_mode=wal")
			}
			db.Close()

			const perWriter = 40
			var wg sync.WaitGroup
			errs := make([]error, 2)
			outs := make([]string, 2)
			for w := 0; w < 2; w++ {
				wg.Add(1)
				go func(w int) {
					defer wg.Done()
					cmd := exec.Command(os.Args[0], "-test.run=TestMultiProcessWriters")
					cmd.Env = append(os.Environ(),
						"SQLITE_WRITER_DB="+path,
						"SQLITE_WRITER_ID="+strconv.Itoa(w),
						"SQLITE_WRITER_ROWS="+strconv.Itoa(perWriter),
					)
					out, err := cmd.CombinedOutput()
					outs[w], errs[w] = string(out), err
				}(w)
			}
			// Read while the writers run: every row seen must be complete.
			deadline := len(outs)
			_ = deadline
			reader, err := Open(path)
			if err != nil {
				t.Fatalf("reader: %v", err)
			}
			// This engine's lock is the whole file, on purpose: it overlaps the bytes the C
			// library locks, so two engines cannot corrupt each other. The cost is that a
			// reader waits for a writer even in write-ahead-log mode, where the C library
			// would let both run. A reader therefore needs a busy timeout, as any C
			// application needs one in rollback-journal mode.
			mustExecT(t, reader, "PRAGMA busy_timeout=5000")
			seen := 0
			for i := 0; i < 20; i++ {
				if got := trimRows(queryText(t, reader, "SELECT count(*) FROM t WHERE body <> 'w' || who || ' ' || id")); got != "0" {
					t.Fatalf("reader saw %q incomplete rows", got)
				}
				seen++
			}
			reader.Close()
			wg.Wait()
			for w := 0; w < 2; w++ {
				if errs[w] != nil {
					t.Fatalf("writer %d failed: %v\n%s", w, errs[w], outs[w])
				}
			}
			check, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer check.Close()
			if got := trimRows(queryText(t, check, "SELECT count(*) FROM t")); got != strconv.Itoa(2*perWriter) {
				present := map[int64]bool{}
				txq, err := check.Begin()
				if err != nil {
					t.Fatal(err)
				}
				rows, err := txq.Query("SELECT id FROM t")
				if err != nil {
					t.Fatal(err)
				}
				for rows.Next() {
					present[rows.Values()[0].Int] = true
				}
				rows.Close()
				txq.Rollback()
				var missing []int64
				for w := 0; w < 2; w++ {
					for i := 1; i <= perWriter; i++ {
						if key := int64((w+1)*1000 + i); !present[key] {
							missing = append(missing, key)
						}
					}
				}
				extra := trimRows(queryText(t, check, "SELECT group_concat(id || ':' || quote(body), ' ') FROM t WHERE body LIKE '%"+
					strconv.FormatInt(missing[0], 10)+"%'"))
				bounds := trimRows(queryText(t, check, "SELECT min(id), max(id) FROM t"))
				pages := trimRows(queryText(t, check, "PRAGMA page_count"))
				free := trimRows(queryText(t, check, "PRAGMA freelist_count"))
				cIntegrity := trimRows(runSQLite(t, path, "PRAGMA integrity_check"))
				t.Fatalf("%s: after both writers the table holds %q rows, want %d (missing %v; rows mentioning it %q; bounds %s; pages %s free %s; C integrity %q)\nwriter 0 log:\n%s\nwriter 1 log:\n%s",
					t.Name(), got, 2*perWriter, missing, extra, bounds, pages, free, cIntegrity, outs[0], outs[1])
			}
			if got := trimRows(queryText(t, check, "SELECT count(DISTINCT who) FROM t")); got != "2" {
				t.Fatalf("rows came from %q writers", got)
			}
			if got := trimRows(queryText(t, check, "PRAGMA integrity_check")); got != "ok" {
				t.Fatalf("integrity: %s", got)
			}
			if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM t;"); got != "ok\n"+strconv.Itoa(2*perWriter)+"\n" {
				t.Fatalf("C answered %q", got)
			}
		})
	}
}

// countVisibleRows counts the rows visible to the handle.
func countVisibleRows(db *DB) int {
	rows, err := db.Query("SELECT count(*) FROM t")
	if err != nil {
		return -1
	}
	n := 0
	for rows.Next() {
		n = int(rows.Values()[0].Int)
	}
	rows.Close()
	return n
}

// writerChild inserts its own rows, retrying while the other process holds the write lock.
func writerChild(t *testing.T) {
	path := os.Getenv("SQLITE_WRITER_DB")
	id, _ := strconv.Atoi(os.Getenv("SQLITE_WRITER_ID"))
	rows, _ := strconv.Atoi(os.Getenv("SQLITE_WRITER_ROWS"))
	db, err := Open(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open: %v\n", err)
		os.Exit(2)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		fmt.Fprintf(os.Stderr, "busy_timeout: %v\n", err)
		os.Exit(2)
	}
	seenRows := 0
	for i := 1; i <= rows; i++ {
		key := (id+1)*1000 + i
		if _, err := db.ExecArgs("INSERT INTO t(id, who, body) VALUES(?,?,?)",
			int64(key), int64(id), fmt.Sprintf("w%d %d", id, key)); err != nil {
			fmt.Fprintf(os.Stderr, "insert %d: %v\n", key, err)
			os.Exit(3)
		}
		// The row count must never fall: a drop means another writer's commit overwrote a
		// page that already held committed rows.
		if n := countVisibleRows(db); n < seenRows {
			fmt.Fprintf(os.Stderr, "writer %d: row count fell from %d to %d after inserting %d\n", id, seenRows, n, key)
			os.Exit(6)
		}
		if n := countVisibleRows(db); n > seenRows {
			seenRows = n
		}
		// Read the row back at once: a row that is visible here and gone at the end was
		// overwritten by the other writer, not lost by its own commit.
		rows2, err := db.Query("SELECT count(*) FROM t WHERE id = ?", int64(key))
		if err != nil {
			fmt.Fprintf(os.Stderr, "read back %d: %v\n", key, err)
			os.Exit(4)
		}
		n := 0
		for rows2.Next() {
			n = int(rows2.Values()[0].Int)
		}
		rows2.Close()
		if n != 1 {
			fmt.Fprintf(os.Stderr, "row %d missing straight after its insert (count %d)\n", key, n)
			os.Exit(5)
		}
	}
}

// TestSecondProcessKeepsForeignFrames pins the failure that the z/OS host reported as
// "row 1025 missing straight after its insert": a write-ahead-log database, a second
// process that has read it, and a commit from the first process in between. The second
// process must neither lose the first process's row nor miss its own.
func TestSecondProcessKeepsForeignFrames(t *testing.T) {
	if os.Getenv("SQLITE_STALE_DB") != "" {
		staleWriterChild(t)
		return
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "stale.db")
	db, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	mustExecT(t, db, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1, 'one')")
	db.Close()

	ready := filepath.Join(dir, "ready")
	go_ := filepath.Join(dir, "go")
	cmd := exec.Command(os.Args[0], "-test.run=TestSecondProcessKeepsForeignFrames")
	cmd.Env = append(os.Environ(), "SQLITE_STALE_DB="+path, "SQLITE_STALE_READY="+ready, "SQLITE_STALE_GO="+go_)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Wait until the child has read, which fixes its view of the log.
	for i := 0; i < 2000; i++ {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if _, err := os.Stat(ready); err != nil {
		t.Fatalf("child never read: %v\n%s", err, out.String())
	}
	// Commit after the child's view: this row lives in the log the child must not truncate.
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, w)
	mustExecT(t, w, "INSERT INTO t VALUES(2, 'two')")
	w.Close()
	if err := os.WriteFile(go_, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child: %v\n%s", err, out.String())
	}
	check, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	got := queryText(t, check, "SELECT group_concat(id, ',') FROM (SELECT id FROM t ORDER BY id)")
	if got != "1,2,3" {
		t.Fatalf("rows left %q, want 1,2,3", got)
	}
	check.Close()
	if out := strings.TrimSpace(runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM t;")); out != "ok\n3" {
		t.Fatalf("C reads %q", out)
	}
}

// staleWriterChild reads the database, waits for the other process to commit, and then
// writes its own row.
func staleWriterChild(t *testing.T) {
	path := os.Getenv("SQLITE_STALE_DB")
	db, err := Open(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open: %v\n", err)
		os.Exit(2)
	}
	defer db.Close()
	noSync(t, db)
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "1" {
		fmt.Fprintf(os.Stderr, "child read %q rows, want 1\n", got)
		os.Exit(3)
	}
	if err := os.WriteFile(os.Getenv("SQLITE_STALE_READY"), nil, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "ready: %v\n", err)
		os.Exit(3)
	}
	for i := 0; i < 2000; i++ {
		if _, err := os.Stat(os.Getenv("SQLITE_STALE_GO")); err == nil {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if _, err := db.Exec("INSERT INTO t VALUES(3, 'three')"); err != nil {
		fmt.Fprintf(os.Stderr, "insert: %v\n", err)
		os.Exit(4)
	}
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "3" {
		fmt.Fprintf(os.Stderr, "child sees %q rows after its insert, want 3\n", got)
		os.Exit(5)
	}
}
