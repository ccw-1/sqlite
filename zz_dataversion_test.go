package sqlite

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

func TestZZDataVersionAcrossProcesses(t *testing.T) {
	if os.Getenv("SQLITE_DV_DB") != "" {
		db, err := Open(os.Getenv("SQLITE_DV_DB"))
		if err != nil {
			os.Exit(2)
		}
		if _, err := db.Exec("INSERT INTO t(body) VALUES('child')"); err != nil {
			os.Exit(3)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "dv.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, body TEXT)")
	before := trimRows(queryText(t, db, "PRAGMA data_version"))
	cmd := exec.Command(os.Args[0], "-test.run=TestZZDataVersionAcrossProcesses")
	cmd.Env = append(os.Environ(), "SQLITE_DV_DB="+path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v %s", err, out)
	}
	after := trimRows(queryText(t, db, "PRAGMA data_version"))
	t.Logf("data_version before %q after %q", before, after)
	if before == after {
		t.Logf("STALE: the handle did not notice the other process's commit")
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t")); got != "1" {
		t.Logf("count after the child's insert: %q (STALE)"+strconv.Itoa(0), got)
	}
	// And the reverse: does a fresh read see the row?
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	t.Logf("fresh handle count %q", trimRows(queryText(t, other, "SELECT count(*) FROM t")))
}
