package sqlite

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A database with the object types the engine supports survives a dump and reload into a
// fresh file, and the C library reads the reloaded file and answers the same questions.
func TestDumpRoundTrip(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	db, err := Create(src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE t(a INTEGER PRIMARY KEY AUTOINCREMENT, b TEXT NOT NULL DEFAULT 'd', c BLOB, d REAL, e INT CHECK (e >= 0))`,
		`CREATE INDEX tb ON t(b)`,
		`CREATE UNIQUE INDEX tc ON t(d) WHERE d IS NOT NULL`,
		`CREATE INDEX texpr ON t(lower(b))`,
		`CREATE TABLE wr(k TEXT, n INT, PRIMARY KEY (k, n)) WITHOUT ROWID`,
		`CREATE TABLE child(id INTEGER PRIMARY KEY, parent INT REFERENCES t(a) ON DELETE CASCADE)`,
		`CREATE TABLE gen(x INT, y INT GENERATED ALWAYS AS (x * 2) VIRTUAL, z INT GENERATED ALWAYS AS (x + 1) STORED)`,
		`CREATE VIEW v AS SELECT a, b FROM t WHERE e IS NULL OR e > 0`,
		`CREATE TABLE log(msg TEXT)`,
		`CREATE TRIGGER tt AFTER INSERT ON t WHEN new.e IS NOT NULL BEGIN INSERT INTO log VALUES('ins ' || new.a); END`,
		`CREATE VIRTUAL TABLE ft USING fts5(body)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for i := 1; i <= 5; i++ {
		if _, err := db.ExecArgs("INSERT INTO t(b,c,d,e) VALUES(?,?,?,?)", "name"+string(rune('a'+i)), []byte{byte(i), 0, 0xff}, float64(i)/2, i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecArgs("INSERT INTO t(b,c,d,e) VALUES(?,NULL,NULL,NULL)", "nulls"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO wr VALUES('k1',1),('k1',2),('k2',1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO child(parent) VALUES(1),(2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO gen(x) VALUES(10),(20)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO ft(body) VALUES('alpha beta'),('gamma alpha')"); err != nil {
		t.Fatal(err)
	}
	var dump bytes.Buffer
	if err := db.Dump(&dump, nil); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// Reload into a fresh database with this engine.
	dst := filepath.Join(dir, "dst.db")
	fresh, err := Create(dst, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Exec(dump.String()); err != nil {
		t.Fatalf("reloading the dump: %v\n%s", err, dump.String())
	}
	fresh.Close()

	queries := []string{
		"SELECT a, b, quote(c), d, e FROM t ORDER BY a;",
		"SELECT k, n FROM wr ORDER BY k, n;",
		"SELECT id, parent FROM child ORDER BY id;",
		"SELECT x, y, z FROM gen ORDER BY x;",
		"SELECT a, b FROM v ORDER BY a;",
		"SELECT msg FROM log ORDER BY rowid;",
		"SELECT count(*) FROM t WHERE b LIKE 'name%';",
		"SELECT count(*) FROM t WHERE lower(b) = 'namea';",
		"SELECT count(*) FROM ft WHERE ft MATCH 'alpha';",
		"SELECT body FROM ft WHERE ft MATCH 'gamma' ORDER BY rowid;",
		"SELECT count(*) FROM sqlite_master WHERE type = 'index';",
		"SELECT name, type FROM sqlite_master ORDER BY type, name;",
		"PRAGMA integrity_check;",
	}
	sql := strings.Join(queries, "\n")
	got := runSQLite(t, dst, sql)
	want := runSQLite(t, src, sql)
	if got != want {
		t.Fatalf("the reloaded file differs from the source:\n reals: %s\n want:  %s", got, want)
	}
	// The C library can load the same dump into a file of its own and answers the same.
	cDst := filepath.Join(dir, "cdst.db")
	cmd := exec.Command(sqliteCLI(t), cDst)
	cmd.Stdin = strings.NewReader(dump.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("C loading the dump: %v\n%s", err, out)
	}
	if again := runSQLite(t, cDst, sql); again != want {
		t.Fatalf("the C library loaded our dump differently:\n got: %s\n want: %s", again, want)
	}
	// The AUTOINCREMENT counter has to survive too: the next insert must get the same rowid
	// in the source, in our reload and in the C library's reload.
	seq := func(path string) string {
		return trimRows(runSQLite(t, path, "SELECT seq FROM sqlite_sequence WHERE name = 't';"))
	}
	if a, b, c := seq(src), seq(dst), seq(cDst); a != b || a != c {
		t.Fatalf("autoincrement counter: source %q, our reload %q, C reload %q", a, b, c)
	}
	next := func(path string) string {
		return trimRows(runSQLite(t, path, "INSERT INTO t(b) VALUES('after'); SELECT max(a) FROM t;"))
	}
	if a, b, c := next(src), next(dst), next(cDst); a != b || a != c {
		t.Fatalf("next rowid after the reload: source %q, ours %q, C %q", a, b, c)
	}
	// Our engine reads the reloaded file the same way too.
	check, err := Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	if n := trimRows(queryText(t, check, "SELECT count(*) FROM t")); n != "7" {
		t.Fatalf("reloaded rows = %q, want 7", n)
	}
	if n := trimRows(queryText(t, check, "SELECT count(*) FROM ft WHERE ft MATCH 'alpha'")); n != "2" {
		t.Fatalf("reloaded full text match = %q, want 2", n)
	}
}
