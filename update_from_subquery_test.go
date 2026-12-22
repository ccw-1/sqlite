package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestUpdateFromSubqueryAliasCollision covers UPDATE ... FROM (subquery) whose alias names an
// existing table, view or shadow object. The C library shadows the outer name, so the alias
// must reach the subquery; this engine materialises the subquery under a generated name and
// renames the statement's uses of the alias to it. Before that it refused the statement.
func TestUpdateFromSubqueryAliasCollision(t *testing.T) {
	ours := filepath.Join(t.TempDir(), "ours.db")
	db, err := Create(ours, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := []string{
		"CREATE TABLE t(a INTEGER PRIMARY KEY, v INT, w INT)",
		"CREATE TABLE s(x INT, y INT)",
		"CREATE TABLE other(a INTEGER PRIMARY KEY, k INT)",
		"CREATE VIEW sv AS SELECT 100 AS x, 200 AS y",
		"INSERT INTO t VALUES(1,0,0),(2,0,0),(3,0,0)",
		"INSERT INTO s VALUES(1,11),(2,22),(3,33)",
		"INSERT INTO other VALUES(1,7),(2,8),(3,9)",
	}
	statements := []string{
		// The alias shadows a real table, and the statement qualifies it twice.
		"UPDATE t SET v = s.y FROM (SELECT 1 AS x, 7 AS y) s WHERE s.x = t.a",
		// The alias shadows a view.
		"UPDATE t SET v = sv.y FROM (SELECT 2 AS x, 99 AS y) sv WHERE sv.x = t.a",
		// The alias shadows a table and the SET clause names a column of the target too.
		"UPDATE t SET w = s.y + t.v FROM (SELECT 2 AS x, 5 AS y UNION ALL SELECT 3, 6) s WHERE s.x = t.a",
		// No collision: the ordinary path.
		"UPDATE t SET v = d.y FROM (SELECT a AS x, 1000 + a AS y FROM other) d WHERE d.x = t.a",
	}
	for _, stmt := range setup {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	oracle := filepath.Join(t.TempDir(), "oracle.db")
	runSQLite(t, oracle, strings.Join(setup, ";\n")+";\n")
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
		if _, errText := runSQLiteOrError(t, oracle, stmt+";\n"); errText != "" {
			t.Fatalf("%s: the C library refused it", stmt)
		}
	}
	want := strings.TrimSpace(runSQLite(t, oracle, "SELECT a, v, w FROM t ORDER BY a;"))
	got := strings.TrimSpace(rowsTextSQLite(collect(t, mustQuery(t, db, "SELECT a, v, w FROM t ORDER BY a"))))
	if got != want {
		t.Fatalf("rows:\n%s\nC:\n%s", got, want)
	}
	// Duplicate column names in the subquery are named c and c:1 by the C library, so a
	// reference to a made-up third name is an error there as well.
	bad := "UPDATE t SET v = u.c1 FROM (SELECT 1 AS c, 2 AS c) u WHERE 1"
	if _, err := db.Exec(bad); err == nil {
		t.Fatalf("a reference to a column the subquery does not have was accepted")
	}
	if _, errText := runSQLiteOrError(t, oracle, bad+";\n"); errText == "" {
		t.Fatalf("the C library accepted the same statement")
	}
	// The materialised table does not survive the statement.
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM sqlite_master WHERE name LIKE '__derived%'")); got != "0" {
		t.Fatalf("%s derived tables were left behind", got)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Fatalf("integrity_check = %q", got)
	}
}

// TestUpdateFromSubqueryWithoutAlias covers the alias-less form, which SQLite accepts.
func TestUpdateFromSubqueryWithoutAlias(t *testing.T) {
	path := filepath.Join(t.TempDir(), "na.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, v INT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,0),(2,0)")
	if _, err := db.Exec("UPDATE t SET v = 5 FROM (SELECT 1 AS a)"); err != nil {
		t.Fatalf("alias-less FROM subquery: %v", err)
	}
	want := strings.TrimSpace(runSQLite(t, path, "SELECT a, v FROM t ORDER BY a;"))
	got := strings.TrimSpace(rowsTextSQLite(collect(t, mustQuery(t, db, "SELECT a, v FROM t ORDER BY a"))))
	if got != want {
		t.Fatalf("rows:\n%s\nC:\n%s", got, want)
	}
}
