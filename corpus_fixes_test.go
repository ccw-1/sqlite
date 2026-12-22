package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func corpusDB(t *testing.T) *DB {
	t.Helper()
	db, err := Create(filepath.Join(t.TempDir(), "fixes.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func mustExecT(t *testing.T, db *DB, sql string) {
	t.Helper()
	if _, err := db.Exec(sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestResultColumnNames(t *testing.T) {
	db := corpusDB(t)
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INT, b TEXT)")
	for _, tc := range []struct{ sql, want string }{
		{"SELECT a FROM t", "a"},
		{"SELECT a AS x FROM t", "x"},
		{"SELECT a*2 AS y FROM t", "y"},
		{"SELECT a, a+1 AS b2 FROM t", "a|b2"},
		{"SELECT * FROM t", "a|b"},
		{"SELECT count(*) FROM t", "count(*)"},
		{"SELECT t.a AS x FROM t JOIN t t2 ON t.a=t2.a", "x"},
		{"SELECT a, count(*) AS n FROM t GROUP BY a", "a|n"},
		{"SELECT a, row_number() OVER () AS rn FROM t", "a|rn"},
		{"SELECT a FROM t UNION SELECT a FROM t", "a"},
	} {
		rows, err := db.Query(tc.sql)
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		got := strings.Join(rows.Columns(), "|")
		rows.Close()
		if got != tc.want {
			t.Errorf("%s: columns %q want %q", tc.sql, got, tc.want)
		}
	}
}

func TestViewInsertInsteadOf(t *testing.T) {
	db := corpusDB(t)
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE base(a INT)")
	mustExecT(t, db, "CREATE VIEW v AS SELECT a*2 AS d FROM base")
	if _, err := db.Exec("INSERT INTO v VALUES(10)"); err == nil {
		t.Fatal("insert into a view without a trigger succeeded")
	}
	mustExecT(t, db, "CREATE TRIGGER v_ins INSTEAD OF INSERT ON v BEGIN INSERT INTO base VALUES(new.d/2); END")
	mustExecT(t, db, "INSERT INTO v VALUES(10)")
	if got := queryText(t, db, "SELECT a FROM base"); got != "5" {
		t.Fatalf("view insert wrote %q", got)
	}
	if got := queryText(t, db, "SELECT * FROM v"); got != "10" {
		t.Fatalf("view read %q", got)
	}
	rows, err := db.Query("SELECT * FROM v")
	if err != nil {
		t.Fatal(err)
	}
	if cols := strings.Join(rows.Columns(), ","); cols != "d" {
		t.Errorf("view star columns %q", cols)
	}
	rows.Close()
}

func TestAliasHidesTableName(t *testing.T) {
	db := corpusDB(t)
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE we(a INT, b INT)")
	mustExecT(t, db, "INSERT INTO we VALUES(1,10),(2,20),(3,30)")
	got := queryText(t, db, "SELECT a, (SELECT count(*) FROM we w2 WHERE w2.b <= we.b) FROM we ORDER BY a")
	if got != "1|1\n2|2\n3|3" {
		t.Fatalf("correlated via the outer table name: %q", got)
	}
	// The hidden table name is not a column qualifier in the same query.
	if _, err := db.Query("SELECT we.a FROM we x WHERE x.a=1"); err == nil {
		t.Fatal("hidden table name resolved")
	}
}

func TestRenameQuotedColumn(t *testing.T) {
	db := corpusDB(t)
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE src(a INT, b TEXT)")
	mustExecT(t, db, "INSERT INTO src VALUES(1,'x')")
	mustExecT(t, db, "CREATE TABLE dst AS SELECT a, b FROM src")
	mustExecT(t, db, "ALTER TABLE dst RENAME COLUMN b TO bb")
	if got := queryText(t, db, "SELECT a, bb FROM dst"); got != "1|x" {
		t.Fatalf("renamed column read %q", got)
	}
	if got := queryText(t, db, "SELECT sql FROM sqlite_master WHERE name='dst'"); !strings.Contains(got, "bb") || strings.Contains(got, `"b"`) {
		t.Fatalf("stored SQL after rename: %q", got)
	}
}

func TestUpsertWithoutRowid(t *testing.T) {
	db := corpusDB(t)
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID")
	mustExecT(t, db, "INSERT INTO w VALUES('a',1)")
	mustExecT(t, db, "INSERT INTO w VALUES('a',9) ON CONFLICT(k) DO UPDATE SET v=v+excluded.v")
	if got := queryText(t, db, "SELECT v FROM w WHERE k='a'"); got != "10" {
		t.Fatalf("upsert result %q", got)
	}
	mustExecT(t, db, "INSERT INTO w VALUES('a',1) ON CONFLICT DO NOTHING")
	if got := queryText(t, db, "SELECT v FROM w WHERE k='a'"); got != "10" {
		t.Fatalf("do nothing changed %q", got)
	}
	mustExecT(t, db, "INSERT INTO w VALUES('b',1) ON CONFLICT(k) DO UPDATE SET v=1 WHERE 0")
	if got := queryText(t, db, "SELECT v FROM w WHERE k='b'"); got != "1" {
		t.Fatalf("upsert with a false WHERE: %q", got)
	}
}

func TestPragmaSetterRows(t *testing.T) {
	db := corpusDB(t)
	defer db.Close()
	for _, tc := range []struct{ sql, want string }{
		{"PRAGMA foreign_keys=ON", ""},
		{"PRAGMA recursive_triggers=ON", ""},
		{"PRAGMA user_version=7", ""},
		{"PRAGMA cache_size=-1000", ""},
		{"PRAGMA busy_timeout=5000", "5000"},
		{"PRAGMA locking_mode=normal", "normal"},
		{"PRAGMA secure_delete=OFF", "0"},
		{"PRAGMA journal_size_limit=1000", "1000"},
		{"PRAGMA mmap_size=0", "0"},
	} {
		if got := queryText(t, db, tc.sql); got != tc.want {
			t.Errorf("%s: rows %q want %q", tc.sql, got, tc.want)
		}
	}
}
