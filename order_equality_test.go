package sqlite

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// An equality that pins an ORDER BY column, and the rowid once the prefix covers
// the whole index key, need no sorter. The rows must come out exactly as the C
// library returns them.
func TestOrderSatisfiedByEquality(t *testing.T) {
	dir := t.TempDir()
	ourPath := filepath.Join(dir, "o.db")
	oraPath := filepath.Join(dir, "c.db")
	schema := `CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b TEXT, c INT);
CREATE INDEX t_a ON t(a);
CREATE INDEX t_ac ON t(a, c);`
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	// Duplicate values so a wrong order is visible.
	for i := 0; i < 60; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?,?,?)", i+1, i%5, "v"+strconv.Itoa(i%3), i%7); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	runSQLite(t, oraPath, schema)
	runSQLite(t, oraPath, "BEGIN; INSERT INTO t SELECT value, ((value-1)%5), 'v'||((value-1)%3), ((value-1)%7) FROM generate_series(1,60); COMMIT;")
	ours, err := Open(ourPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ours.Close()
	queries := []string{
		"SELECT id FROM t WHERE a = 3 ORDER BY a",
		"SELECT id FROM t WHERE a = 3 ORDER BY a DESC",
		"SELECT id FROM t WHERE a = 3 ORDER BY id",
		"SELECT id FROM t WHERE a = 3 ORDER BY id DESC",
		"SELECT id FROM t WHERE a = 3 AND c = 2 ORDER BY id DESC",
		"SELECT id, c FROM t WHERE a = 3 ORDER BY c, id",
		"SELECT id, c FROM t WHERE a = 3 ORDER BY c DESC, id DESC",
	}
	for _, q := range queries {
		got := strings.TrimSpace(rowsText(collect(t, mustQuery(t, ours, q))))
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		if got != want {
			t.Fatalf("%s:\n got %q\nwant %q", q, got, want)
		}
	}
}
