package sqlite

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestRTreeNodeRead reads r-tree tables created by C SQLite, whose storage is
// the node/parent/rowid layout rather than this engine's flat shadow table.
func TestRTreeNodeRead(t *testing.T) {
	if !oracleHasModule(t, "rtree") {
		t.Skip("oracle has no rtree module")
	}
	path := filepath.Join(t.TempDir(), "r.db")
	setup := `CREATE VIRTUAL TABLE r USING rtree(id, x1, x2, y1, y2);
CREATE VIRTUAL TABLE i USING rtree_i32(id, a, b);
`
	runSQLite(t, path, setup)
	var ins strings.Builder
	ins.WriteString("BEGIN;\n")
	for n := 1; n <= 400; n++ {
		fmt.Fprintf(&ins, "INSERT INTO r VALUES(%d, %d, %d, %d, %d);\n", n, n*2, n*2+5, -n, -n+5)
		fmt.Fprintf(&ins, "INSERT INTO i VALUES(%d, %d, %d);\n", n, -n, n)
	}
	ins.WriteString("COMMIT;\n")
	runSQLite(t, path, ins.String())
	// The tree must be deeper than one node for this to be a real test.
	out := runSQLite(t, path, "SELECT count(*) FROM r_node;")
	if strings.TrimSpace(out) == "1" {
		t.Fatal("expected a multi node tree")
	}

	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT count(*), min(id), max(id) FROM r",
		"SELECT count(*), sum(id) FROM i",
		"SELECT id, x1, x2, y1, y2 FROM r WHERE id <= 5 ORDER BY id",
		"SELECT typeof(id), typeof(x1), typeof(y2) FROM r WHERE id=1",
		"SELECT count(*) FROM r WHERE x1 >= 100 AND x2 <= 120",
		"SELECT id FROM r WHERE x1 <= 4 AND x2 >= 4 AND y1 <= -1 AND y2 >= -1",
		"SELECT typeof(id), typeof(a), id, a, b FROM i WHERE id <= 3 ORDER BY id",
		"SELECT count(*) FROM i WHERE a >= -10 AND b <= 10",
	}
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		if got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	// Reading must not damage the file.
	if out := strings.TrimSpace(runSQLite(t, path, "PRAGMA integrity_check;")); out != "ok" {
		t.Fatalf("integrity after reading: %s", out)
	}
	// The full table matches the C shell row for row.
	want := strings.TrimSpace(runSQLite(t, path, "SELECT id,x1,x2,y1,y2 FROM r ORDER BY id;"))
	rows, err := db.Query("SELECT id,x1,x2,y1,y2 FROM r ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
		t.Fatalf("full table differs (%d vs %d rows)", len(got), len(want))
	}
}

func TestRTreeNodeEmpty(t *testing.T) {
	if !oracleHasModule(t, "rtree") {
		t.Skip("oracle has no rtree module")
	}
	path := filepath.Join(t.TempDir(), "e.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE r USING rtree(id, x1, x2);\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT count(*) FROM r")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "0" {
		t.Fatalf("empty rtree: %q", got)
	}
}

var _ = sort.Strings

// TestRTreeNodeWrite writes r-tree tables in SQLite's node format and checks
// the result with the C library.
func TestRTreeNodeWrite(t *testing.T) {
	if !oracleHasModule(t, "rtree") {
		t.Skip("oracle has no rtree module")
	}
	path := filepath.Join(t.TempDir(), "w.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE r USING rtree(id, x1, x2, y1, y2);\nINSERT INTO r VALUES(1,0,5,0,5);\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for n := 2; n <= 300; n++ {
		if _, err := tx.Exec(fmt.Sprintf("INSERT INTO r VALUES(%d,%d,%d,%d,%d)", n, n, n+10, -n, -n+10)); err != nil {
			t.Fatalf("insert %d: %v", n, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE r SET x2=1000 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM r WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM r WHERE x1 >= 250"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if out := strings.TrimSpace(runSQLite(t, path, "SELECT rtreecheck('r');")); out != "ok" {
		t.Fatalf("rtreecheck: %s", out)
	}
	if out := strings.TrimSpace(runSQLite(t, path, "PRAGMA integrity_check;")); out != "ok" {
		t.Fatalf("integrity: %s", out)
	}
	queries := []string{
		"SELECT count(*), min(id), max(id) FROM r",
		"SELECT id, x1, x2, y1, y2 FROM r ORDER BY id LIMIT 5",
		"SELECT x2 FROM r WHERE id=1",
		"SELECT count(*) FROM r WHERE x1 >= 250",
	}
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := db.Query(q)
		if err != nil {
			db.Close()
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		db.Close()
		if got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}

// TestRTreeNodeCreate creates the table here and lets the C library use it.
func TestRTreeNodeCreate(t *testing.T) {
	if !oracleHasModule(t, "rtree") {
		t.Skip("oracle has no rtree module")
	}
	path := filepath.Join(t.TempDir(), "c.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE VIRTUAL TABLE r USING rtree(id, x1, x2);"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 200; n++ {
		if _, err := tx.Exec(fmt.Sprintf("INSERT INTO r VALUES(%d,%d,%d)", n, n*2, n*2+3)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if out := strings.TrimSpace(runSQLite(t, path, "SELECT rtreecheck('r');")); out != "ok" {
		t.Fatalf("rtreecheck: %s", out)
	}
	// The C library can insert and query the table.
	runSQLite(t, path, "INSERT INTO r VALUES(500, 0, 1);\n")
	want := strings.TrimSpace(runSQLite(t, path, "SELECT count(*), sum(id) FROM r;"))
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT count(*), sum(id) FROM r")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
		t.Fatalf("count after C insert: %q want %q", got, want)
	}
	rows, err = db.Query("SELECT id FROM r WHERE x1 <= 10 AND x2 >= 10 ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); !strings.Contains(got, "5") {
		t.Fatalf("range query: %q", got)
	}
}
