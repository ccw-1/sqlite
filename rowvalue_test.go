package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func rowDB(t *testing.T) *DB {
	t.Helper()
	db, err := Create(filepath.Join(t.TempDir(), "row.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExecT(t, db, "CREATE TABLE rv(a INT, b INT)")
	mustExecT(t, db, "INSERT INTO rv VALUES(1,2),(1,3),(2,1),(NULL,2)")
	return db
}

func TestRowValueComparison(t *testing.T) {
	db := rowDB(t)
	for _, tc := range []struct{ sql, want string }{
		{"SELECT (1,2) = (1,2)", "1"},
		{"SELECT (1,2) = (1,3)", "0"},
		{"SELECT (1,2) <> (1,3)", "1"},
		{"SELECT (1,2) < (1,3)", "1"},
		{"SELECT (1,3) < (1,2)", "0"},
		{"SELECT (2,1) > (1,9)", "1"},
		{"SELECT (1,2) <= (1,2)", "1"},
		{"SELECT (1,2) >= (1,2)", "1"},
		{"SELECT (1,3) <= (1,2)", "0"},
		// A NULL pair before any difference makes the comparison unknown.
		{"SELECT quote((NULL,1) = (NULL,1))", "NULL"},
		{"SELECT quote((1,2) = (1,NULL))", "NULL"},
		{"SELECT quote((1,NULL) < (2,1))", "1"},
		{"SELECT quote((2,1) < (1,NULL))", "0"},
		{"SELECT quote((1,2) <> (1,NULL))", "NULL"},
		{"SELECT a,b FROM rv WHERE (a,b) = (1,3)", "1|3"},
		{"SELECT a,b FROM rv WHERE (a,b) < (2,1) ORDER BY a,b", "1|2\n1|3"},
		{"SELECT a,b FROM rv WHERE (a,b) >= (1,2) ORDER BY a,b", "1|2\n1|3\n2|1"},
		{"SELECT count(*) FROM rv WHERE (a,b) IN ((1,2),(2,1))", "2"},
		{"SELECT a,b FROM rv WHERE (a,b) NOT IN ((1,2),(2,1)) ORDER BY a,b", "1|3"},
		// A NULL item makes a non matching NOT IN unknown.
		{"SELECT quote((9,9) NOT IN ((1,NULL)))", "1"},
	} {
		if got := queryText(t, db, tc.sql); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.sql, got, tc.want)
		}
	}
}

func TestRowValueParameters(t *testing.T) {
	db := rowDB(t)
	if got := queryTextArgsT(t, db, "SELECT a,b FROM rv WHERE (a,b) = (?,?)", 1, 3); got != "1|3" {
		t.Fatalf("row equal with parameters: %q", got)
	}
	if got := queryTextArgsT(t, db, "SELECT count(*) FROM rv WHERE (a,b) IN ((?,?),(?,?))", 1, 2, 2, 1); got != "2" {
		t.Fatalf("row IN with parameters: %q", got)
	}
}

func TestRowValueDML(t *testing.T) {
	db := rowDB(t)
	mustExecT(t, db, "UPDATE rv SET b=9 WHERE (a,b) = (1,2)")
	if got := queryText(t, db, "SELECT b FROM rv WHERE a=1 AND b=9"); got != "9" {
		t.Fatalf("row value update: %q", got)
	}
	mustExecT(t, db, "DELETE FROM rv WHERE (a,b) = (2,1)")
	if got := queryText(t, db, "SELECT count(*) FROM rv"); got != "3" {
		t.Fatalf("row value delete: %q", got)
	}
	// A row value in the SET target is the multi-column assignment form.
	mustExecT(t, db, "UPDATE rv SET (a,b) = (7,8) WHERE (a,b) = (1,9)")
	if got := queryText(t, db, "SELECT a,b FROM rv WHERE a=7"); got != "7|8" {
		t.Fatalf("multi column set: %q", got)
	}
}

func TestRowValueMisuse(t *testing.T) {
	db := rowDB(t)
	for _, sql := range []string{
		"SELECT (1,2)",
		"SELECT (1,2) = 3",
		"SELECT (1,2) = (1,2,3)",
		"SELECT (1,2) + 1",
		"SELECT a FROM rv WHERE (a,b) IN (1,2)",
	} {
		if _, err := db.Query(sql); err == nil {
			t.Errorf("%s was accepted", sql)
		}
	}
}

func queryTextArgsT(t *testing.T, db *DB, q string, args ...any) string {
	t.Helper()
	rows, err := db.Query(q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return strings.TrimSpace(rowsText(collect(t, rows)))
}

func TestRowValueInSubquery(t *testing.T) {
	db := rowDB(t)
	mustExecT(t, db, "CREATE TABLE rp(x INT, y INT)")
	mustExecT(t, db, "INSERT INTO rp VALUES(1,2),(2,9),(1,3)")
	for _, tc := range []struct{ sql, want string }{
		{"SELECT a,b FROM rv WHERE (a,b) IN (SELECT x,y FROM rp) ORDER BY a,b", "1|2\n1|3"},
		{"SELECT a,b FROM rv WHERE (a,b) NOT IN (SELECT x,y FROM rp) ORDER BY a,b", "2|1"},
		{"SELECT count(*) FROM rv WHERE (a,b) IN (SELECT x,y FROM rp)", "2"},
		{"SELECT a,b FROM rv WHERE (a,b) IN (SELECT 1, 3)", "1|3"},
		{"SELECT a,b FROM rv WHERE (a,b) IN (SELECT x,y FROM rp WHERE rp.x = rv.a) ORDER BY a,b", "1|2\n1|3"},
		{"SELECT a,b FROM rv WHERE (a,b) NOT IN (SELECT x,y FROM rp WHERE rp.x = rv.a) ORDER BY a,b", "|2\n2|1"},
	} {
		if got := queryText(t, db, tc.sql); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.sql, got, tc.want)
		}
	}
	// A row value compared with a subquery of another width is an error, as in
	// SQLite.
	if _, err := db.Query("SELECT a,b FROM rv WHERE (a,b) IN (SELECT x FROM rp)"); err == nil {
		t.Fatal("width mismatch accepted")
	}
}

func TestUpdateFromSubquery(t *testing.T) {
	db := corpusDB(t)
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE su(a INT, b INT)")
	mustExecT(t, db, "INSERT INTO su VALUES(1,1),(2,2),(3,3)")
	mustExecT(t, db, "UPDATE su SET b=s2.b*2 FROM (SELECT 1 AS k, 7 AS b UNION ALL SELECT 2, 8) s2 WHERE s2.k=su.a")
	if got := queryText(t, db, "SELECT a,b FROM su ORDER BY a"); got != "1|14\n2|16\n3|3" {
		t.Fatalf("derived source: %q", got)
	}
	// The source is read once, before any row is written.
	mustExecT(t, db, "UPDATE su SET b=x.n FROM (SELECT a AS k, a*10 AS n FROM su) x WHERE x.k=su.a")
	if got := queryText(t, db, "SELECT a,b FROM su ORDER BY a"); got != "1|10\n2|20\n3|30" {
		t.Fatalf("self referencing source: %q", got)
	}
	// An AS alias works, and parameters bind.
	mustExecT(t, db, "UPDATE su SET b=p.n FROM (SELECT 1 AS k, 5 AS n) AS p WHERE p.k=su.a")
	if got := queryText(t, db, "SELECT b FROM su WHERE a=1"); got != "5" {
		t.Fatalf("AS alias: %q", got)
	}
	if _, err := db.ExecArgs("UPDATE su SET b=? FROM (SELECT 1 AS k, 9 AS n) p WHERE p.k=su.a", 42); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT b FROM su WHERE a=1"); got != "42" {
		t.Fatalf("bound parameter: %q", got)
	}
	// The materialised source does not survive the statement.
	if got := queryText(t, db, "SELECT count(*) FROM sqlite_master WHERE name='p'"); got != "0" {
		t.Fatalf("temporary source left behind: %q", got)
	}
	// A subquery without an alias is accepted, as SQLite accepts it: the
	// source gets an internal name.
	if _, err := db.Exec("UPDATE su SET b=7 FROM (SELECT 1 AS k)"); err != nil {
		t.Fatalf("unaliased subquery: %v", err)
	}
	if got := queryText(t, db, "SELECT b FROM su WHERE a=1"); got != "7" {
		t.Fatalf("unaliased source: %q", got)
	}
}
