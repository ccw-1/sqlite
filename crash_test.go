package sqlite

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// A writer killed with SIGKILL part way through a stream of autocommit inserts must leave a
// file that both engines can read, with a contiguous prefix of the rows and no torn value,
// and it must stay writable.
func TestCrashMidCommit(t *testing.T) {
	if os.Getenv("SQLITE_CRASH_DB") != "" {
		crashChild(t)
		return
	}
	rounds := 12
	if s := os.Getenv("CRASH_ROUNDS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			rounds = n
		}
	}
	modes := []string{"rollback", "wal"}
	for round := 0; round < rounds; round++ {
		mode := modes[round%len(modes)]
		t.Run(fmt.Sprintf("%s-%d", mode, round), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "c.db")
			db, err := Create(path, Options{PageSize: 1024})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, body TEXT)"); err != nil {
				t.Fatal(err)
			}
			if mode == "wal" {
				if _, err := db.Exec("PRAGMA journal_mode=wal"); err != nil {
					t.Fatal(err)
				}
			}
			db.Close()
			cmd := exec.Command(os.Args[0], "-test.run=TestCrashMidCommit")
			cmd.Env = append(os.Environ(),
				"SQLITE_CRASH_DB="+path,
				"SQLITE_CRASH_MODE="+mode,
			)
			cmd.Stdout, cmd.Stderr = nil, nil
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// Wait until the child has committed a few rows (it writes a marker file), then
			// kill it without warning. A fixed delay is not portable: a slower host may not
			// have finished a single commit.
			marker := path + ".marker"
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
					t.Fatalf("the writer never committed a row")
				}
				time.Sleep(time.Millisecond)
			}
			time.Sleep(time.Duration(round%3) * time.Millisecond)
			_ = cmd.Process.Kill()
			_ = cmd.Wait()

			check, err := Open(path)
			if err != nil {
				t.Fatalf("reopening after the kill: %v", err)
			}
			if got := trimRows(queryText(t, check, "PRAGMA integrity_check")); got != "ok" {
				t.Fatalf("integrity after the kill: %s", got)
			}
			count := trimRows(queryText(t, check, "SELECT count(*) FROM t"))
			n, err := strconv.Atoi(count)
			if err != nil {
				t.Fatalf("count %q: %v", count, err)
			}
			if n == 0 {
				t.Fatalf("no committed rows survived")
			}
			// The rows are a contiguous prefix and every value matches its id, so no
			// commit was torn and none was skipped.
			if got := trimRows(queryText(t, check, "SELECT min(id), max(id) FROM t")); got != "1|"+strconv.Itoa(n) {
				t.Fatalf("ids are %q for %d rows", got, n)
			}
			if got := trimRows(queryText(t, check, "SELECT count(*) FROM t WHERE body <> 'payload ' || id")); got != "0" {
				t.Fatalf("%s rows have a torn value", got)
			}
			// The file accepts another write, and it survives the next reopen.
			if _, err := check.Exec("INSERT INTO t(body) VALUES('after')"); err != nil {
				t.Fatalf("writing after the kill: %v", err)
			}
			check.Close()
			again, err := Open(path)
			if err != nil {
				t.Fatalf("second reopen: %v", err)
			}
			if got := trimRows(queryText(t, again, "SELECT count(*) FROM t")); got != strconv.Itoa(n+1) {
				t.Fatalf("after the extra write the table holds %q rows, want %d", got, n+1)
			}
			again.Close()
			// And the C library agrees that the file is sound.
			if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM t;"); got != "ok\n"+strconv.Itoa(n+1)+"\n" {
				t.Fatalf("C answered %q", got)
			}
		})
	}
}

// crashChild inserts rows in autocommit until it is killed.
func crashChild(t *testing.T) {
	path := os.Getenv("SQLITE_CRASH_DB")
	db, err := Open(path)
	if err != nil {
		os.Exit(2)
	}
	marker := path + ".marker"
	for i := 1; ; i++ {
		if _, err := db.ExecArgs("INSERT INTO t(id, body) VALUES(?,?)", int64(i), "payload "+strconv.Itoa(i)); err != nil {
			os.Exit(3)
		}
		if i == 3 {
			// Tell the parent that commits are landing, so it can kill at a useful moment.
			if f, err := os.Create(marker); err == nil {
				f.Close()
			}
		}
	}
}
