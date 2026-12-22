package sqlite

import (
	"path/filepath"
	"testing"
)

// Review finding F8: VACUUM rebuilt the file through a dump, so the header fields a
// dump cannot carry were reset. user_version, application_id, the reserved byte count
// and the journal mode now survive; ATTACHed databases and TEMP tables still do not,
// because the handle is closed and reopened. That remainder is recorded in
// docs/GAPS.md.
func TestVacuumKeepsHeaderState(t *testing.T) {
	for _, wal := range []bool{false, true} {
		name := "rollback"
		if wal {
			name = "wal"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "vs.db")
			db, err := Create(path, Options{Reserved: 32, WAL: wal})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
			mustExecT(t, db, "INSERT INTO t VALUES(1,'x'),(2,'y')")
			mustExecT(t, db, "PRAGMA user_version=42")
			mustExecT(t, db, "PRAGMA application_id=7")
			wantMode := "delete"
			if wal {
				wantMode = "wal"
			}
			if got := trimRows(queryText(t, db, "PRAGMA journal_mode")); got != wantMode {
				t.Fatalf("journal_mode before VACUUM = %q, want %q", got, wantMode)
			}
			if err := db.Vacuum(); err != nil {
				t.Fatal(err)
			}
			if got := trimRows(queryText(t, db, "PRAGMA user_version")); got != "42" {
				t.Errorf("user_version after VACUUM = %q, want 42", got)
			}
			if got := trimRows(queryText(t, db, "PRAGMA application_id")); got != "7" {
				t.Errorf("application_id after VACUUM = %q, want 7", got)
			}
			if got := trimRows(queryText(t, db, "PRAGMA journal_mode")); got != wantMode {
				t.Errorf("journal_mode after VACUUM = %q, want %q", got, wantMode)
			}
			if got := db.hdr.Reserved; got != 32 {
				t.Errorf("reserved bytes after VACUUM = %d, want 32", got)
			}
			if got := trimRows(queryText(t, db, "SELECT count(*) FROM t")); got != "2" {
				t.Errorf("rows after VACUUM = %q, want 2", got)
			}
			if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
				t.Errorf("integrity: %s", got)
			}
			// VACUUM INTO carries the same header fields.
			into := filepath.Join(t.TempDir(), "into.db")
			if err := db.VacuumInto(into); err != nil {
				t.Fatal(err)
			}
			cp, err := Open(into)
			if err != nil {
				t.Fatal(err)
			}
			defer cp.Close()
			if got := trimRows(queryText(t, cp, "PRAGMA user_version")); got != "42" {
				t.Errorf("VACUUM INTO user_version = %q, want 42", got)
			}
			if got := trimRows(queryText(t, cp, "PRAGMA application_id")); got != "7" {
				t.Errorf("VACUUM INTO application_id = %q, want 7", got)
			}
			if got := cp.hdr.Reserved; got != 32 {
				t.Errorf("VACUUM INTO reserved = %d, want 32", got)
			}
			if got := trimRows(queryText(t, cp, "SELECT count(*) FROM t")); got != "2" {
				t.Errorf("VACUUM INTO rows = %q, want 2", got)
			}
		})
	}
}

// Review finding F8: VACUUM closed and reopened the file, which closed the attached
// databases. A file-backed attachment is re-attached now; a :memory: one has no file
// and does not survive (docs/GAPS.md).
func TestVacuumKeepsAttachedDatabase(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "m.db")
	auxPath := filepath.Join(dir, "aux.db")
	db, err := Create(main, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Attach(auxPath, "aux"); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE TABLE t(a)")
	mustExecT(t, db, "INSERT INTO t VALUES(1)")
	mustExecT(t, db, "CREATE TABLE aux.u(b)")
	mustExecT(t, db, "INSERT INTO aux.u VALUES(42)")
	mustExecT(t, db, "PRAGMA user_version=9")
	if err := db.Vacuum(); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT b FROM aux.u")); got != "42" {
		t.Errorf("attached row after VACUUM = %q, want 42", got)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM main.t")); got != "1" {
		t.Errorf("main rows after VACUUM = %q", got)
	}
	if got := trimRows(queryText(t, db, "PRAGMA user_version")); got != "9" {
		t.Errorf("user_version after VACUUM = %q, want 9", got)
	}
	// The attachment is writable and listed again.
	mustExecT(t, db, "INSERT INTO aux.u VALUES(43)")
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM aux.u")); got != "2" {
		t.Errorf("attached rows after a write = %q, want 2", got)
	}
	names := trimRows(queryText(t, db, "SELECT group_concat(name, ',') FROM pragma_database_list"))
	if names != "main,aux" {
		t.Errorf("database_list = %q, want main,aux", names)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity: %s", got)
	}
}

// A TEMP table and a database ATTACHed as :memory: live in files the engine creates, and
// closing the handle removed them. VACUUM keeps those files now, so both survive.
func TestVacuumKeepsTempObjects(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a)")
	mustExecT(t, db, "INSERT INTO t VALUES(1)")
	if err := db.CreateTempTable("CREATE TEMP TABLE tt(b)"); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "INSERT INTO tt VALUES(7)")
	if err := db.Attach("", "mem"); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE TABLE mem.m(c)")
	mustExecT(t, db, "INSERT INTO mem.m VALUES(9)")
	if err := db.Vacuum(); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT b FROM tt")); got != "7" {
		t.Errorf("temp table row after VACUUM = %q, want 7", got)
	}
	if got := trimRows(queryText(t, db, "SELECT c FROM mem.m")); got != "9" {
		t.Errorf(":memory: attachment row after VACUUM = %q, want 9", got)
	}
	// Both are still writable, and the main database kept its row.
	if err := db.CreateTempObject("CREATE TEMP TABLE tt2(d)"); err != nil {
		t.Errorf("create temp table after VACUUM: %v", err)
	}
	mustExecT(t, db, "INSERT INTO tt VALUES(8)")
	mustExecT(t, db, "INSERT INTO mem.m VALUES(10)")
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM tt")); got != "2" {
		t.Errorf("temp rows = %q, want 2", got)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM mem.m")); got != "2" {
		t.Errorf("memory attachment rows = %q, want 2", got)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t")); got != "1" {
		t.Errorf("main rows = %q, want 1", got)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity: %s", got)
	}
}
