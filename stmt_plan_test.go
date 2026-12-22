package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// A prepared statement keeps its own parsed UPDATE or DELETE plan, so the plan
// must be resolved again when the schema changes under it.
func TestStatementPlanReuse(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "sp.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES(1,'x'),(2,'y'),(3,'z')"); err != nil {
		t.Fatal(err)
	}
	upd, err := db.Prepare("UPDATE t SET b=? WHERE a=?")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := upd.Exec("v"+strings.Repeat("!", i), int64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.TrimSpace(queryText(t, db, "SELECT group_concat(b) FROM t")); got != "v,v!,v!!" {
		t.Fatalf("after updates: %q", got)
	}
	// A new column moves the resolved positions, so the plan resolves again.
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN c INT"); err != nil {
		t.Fatal(err)
	}
	if _, err := upd.Exec("after", int64(2)); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(queryText(t, db, "SELECT b FROM t WHERE a=2")); got != "after" {
		t.Fatalf("after ALTER: %q", got)
	}
	// A renamed column makes the old statement fail, as re-preparing it in the
	// C library would; a new statement binds the new name.
	if _, err := db.Exec("ALTER TABLE t RENAME COLUMN b TO label"); err != nil {
		t.Fatal(err)
	}
	if _, err := upd.Exec("renamed", int64(3)); err == nil {
		t.Fatal("statement kept the renamed column working")
	}
	renamed, err := db.Prepare("UPDATE t SET label=? WHERE a=?")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := renamed.Exec("renamed", int64(3)); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(queryText(t, db, "SELECT label FROM t WHERE a=3")); got != "renamed" {
		t.Fatalf("after rename: %q", got)
	}
	// DELETE keeps its own plan and honours the same schema changes.
	del, err := db.Prepare("DELETE FROM t WHERE a=?")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := del.Exec(int64(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN d REAL"); err != nil {
		t.Fatal(err)
	}
	if _, err := del.Exec(int64(2)); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(queryText(t, db, "SELECT group_concat(a) FROM t")); got != "3" {
		t.Fatalf("after deletes: %q", got)
	}
	// An INSERT statement keeps the text path and still works.
	ins, err := db.Prepare("INSERT INTO t VALUES(?,?,?,?)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ins.Exec(int64(4), "w", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(queryText(t, db, "SELECT count(*) FROM t")); got != "2" {
		t.Fatalf("after insert: %q", got)
	}
	// A statement whose SQL is not DML keeps the text path.
	sel, err := db.Prepare("SELECT count(*) FROM t WHERE a > ?")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := sel.Query(int64(1))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("select: %q", got)
	}
}
