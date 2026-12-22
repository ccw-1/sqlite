package sqlite

import (
	"path/filepath"
	"testing"
)

// A simple INSERT plan binds parameters without cloning expressions; a plan
// holding an expression keeps the general path. Both must produce the same
// rows.
func TestInsertPlanSimpleAndGeneral(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "p.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INT PRIMARY KEY, b TEXT, c REAL)")
	st, err := db.Prepare("INSERT INTO t VALUES(?,?,?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := st.Exec(i+1, "v", float64(i)/2); err != nil {
			t.Fatal(err)
		}
	}
	// The same statement with a column list and a text parameter.
	st2, err := db.Prepare("INSERT INTO t(a,b) VALUES(?,?)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st2.Exec(9, "nine"); err != nil {
		t.Fatal(err)
	}
	// An expression in the value list takes the general path.
	st3, err := db.Prepare("INSERT INTO t VALUES(?, upper(?), ? + 1)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st3.Exec(10, "ten", 1.5); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT a,b,quote(c) FROM t ORDER BY a"); got != "1|v|0.0\n2|v|0.5\n3|v|1.0\n4|v|1.5\n5|v|2.0\n9|nine|NULL\n10|TEN|2.5" {
		t.Fatalf("rows: %q", got)
	}
	// OR IGNORE and OR REPLACE take the simple path too.
	st4, err := db.Prepare("INSERT OR IGNORE INTO t VALUES(?,?,?)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st4.Exec(1, "dup", 0.0); err != nil {
		t.Fatal(err)
	}
	st5, err := db.Prepare("INSERT OR REPLACE INTO t VALUES(?,?,?)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st5.Exec(1, "new", 9.0); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT b FROM t WHERE a=1"); got != "new" {
		t.Fatalf("replace: %q", got)
	}
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "7" {
		t.Fatalf("count: %q", got)
	}
	// A wrong argument count is reported, not ignored.
	if _, err := st.Exec(1); err == nil {
		t.Fatal("missing argument accepted")
	}
	if _, err := st.Exec(1, "x", 1.0, 2.0); err == nil {
		t.Fatal("extra argument accepted")
	}
}
