package sqlite

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ATTACH accepts the "file:" URI forms the C library accepts: mode=ro, mode=rw,
// mode=rwc, immutable and the options that are accepted and ignored.
func TestAttachURI(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	makeDB, err := Create(src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{"CREATE TABLE t(a)", "INSERT INTO t VALUES(1)"} {
		if _, err := makeDB.Exec(st); err != nil {
			t.Fatal(err)
		}
	}
	makeDB.Close()

	open := func(t *testing.T) *DB {
		t.Helper()
		db, err := Create(filepath.Join(dir, "main.db"), Options{Overwrite: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}

	// mode=ro reads and refuses writes with the C library's message.
	db := open(t)
	if _, err := db.Exec("ATTACH 'file:" + src + "?mode=ro' AS r"); err != nil {
		t.Fatalf("attach ro: %v", err)
	}
	if got := queryText(t, db, "SELECT a FROM r.t"); got != "1" && got != "1\n" {
		t.Fatalf("read through the read-only attachment: %q", got)
	}
	_, werr := db.Exec("INSERT INTO r.t VALUES(2)")
	if werr == nil {
		t.Fatalf("a write through the read-only attachment was accepted")
	}
	if !strings.Contains(werr.Error(), "attempt to write a readonly database") {
		t.Fatalf("write error: %v", werr)
	}
	// The C library says the same thing about the same statement.
	cOut := runSQLiteToStrings(t, src, "ATTACH 'file:"+src+"?mode=ro' AS r;\nINSERT INTO r.t VALUES(2);\n")
	if !strings.Contains(cOut, "attempt to write a readonly database") {
		t.Fatalf("C library message: %q", cOut)
	}
	// immutable=1 is read only as well, and cache= is accepted.
	if _, err := db.Exec("ATTACH 'file:" + src + "?immutable=1&cache=private' AS i"); err != nil {
		t.Fatalf("attach immutable: %v", err)
	}
	if _, err := db.Exec("INSERT INTO i.t VALUES(2)"); err == nil {
		t.Fatalf("a write through an immutable attachment was accepted")
	}
	// mode=rw needs the file to exist, mode=rwc creates it.
	if _, err := db.Exec("ATTACH 'file:" + filepath.Join(dir, "missing.db") + "?mode=rw' AS m"); err == nil {
		t.Fatalf("mode=rw on a missing file was accepted")
	}
	created := filepath.Join(dir, "created.db")
	if _, err := db.Exec("ATTACH 'file:" + created + "?mode=rwc' AS c"); err != nil {
		t.Fatalf("mode=rwc: %v", err)
	}
	if _, err := db.Exec("CREATE TABLE c.x(v)"); err != nil {
		t.Fatalf("create in the rwc attachment: %v", err)
	}
	// An unknown parameter is refused.
	if _, err := db.Exec("ATTACH 'file:" + src + "?mode=ro&bogus=1' AS b"); err == nil {
		t.Fatalf("an unknown URI parameter was accepted")
	}
}

// The read-only handle itself refuses writes, and the message is the C one.
func TestOpenReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ro.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES(1)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if got := queryText(t, ro, "SELECT a FROM t"); got != "1" && got != "1\n" {
		t.Fatalf("read: %q", got)
	}
	if _, err := ro.Exec("INSERT INTO t VALUES(2)"); err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("write on a read-only handle: %v", err)
	}
	// The file is unchanged.
	rw, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	if got := queryText(t, rw, "SELECT count(*) FROM t"); got != "1" && got != "1\n" {
		t.Fatalf("rows after the refused write: %q", got)
	}
}

// runSQLiteToStrings runs a script and returns whatever the shell printed,
// errors included (the C shell reports SQL errors on standard error).
func runSQLiteToStrings(t *testing.T, path, script string) string {
	t.Helper()
	cmd := exec.Command(sqliteCLI(t), "-batch", "-noheader", path)
	cmd.Stdin = strings.NewReader(script)
	combined, _ := cmd.CombinedOutput()
	_ = prepareDBFile(path)
	return string(combined)
}
