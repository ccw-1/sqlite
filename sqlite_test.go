package sqlite

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// homeDir returns the user's home directory. Tests use it instead of a
// hard-coded workstation path.
func homeDir() (string, error) {
	if home := os.Getenv("HOME"); home != "" {
		return home, nil
	}
	return os.UserHomeDir()
}

func sqliteCLI(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("SQLITE3"); p != "" {
		return p
	}
	home, homeErr := homeDir()
	paths := []string{os.Getenv("SQLITE3_BIN")}
	if homeErr == nil {
		paths = append(paths,
			filepath.Join(home, "sqlite/sqlite3"),
			filepath.Join(home, "sqlite-src-3540100/sqlite3"),
			filepath.Join(home, "Downloads/sqlite-src-3540100/sqlite3"),
		)
	}
	paths = append(paths, "sqlite3")
	for _, p := range paths {
		if p == "" {
			continue
		}
		if q, err := exec.LookPath(p); err == nil {
			return q
		}
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	t.Skip("sqlite3 CLI not found; set SQLITE3")
	return ""
}

// noSync turns off fsync on a database a differential test writes. Such a test compares
// answers and the bytes in the file; the crash tests keep the default, because waiting for
// the disk is the whole point there.
func noSync(t *testing.T, db *DB) {
	t.Helper()
	if _, err := db.Exec("PRAGMA synchronous=OFF"); err != nil {
		t.Fatalf("synchronous=OFF: %v", err)
	}
}

func runSQLite(t *testing.T, db, sql string) string {
	t.Helper()
	return runSQLiteCmd(t, db, sql)
}

// runSQLiteCmd runs sql through the C shell, after any extra -cmd arguments.
// A pragma such as foreign_keys lives on one connection, so a test that needs
// it on must pass it for every statement.
func runSQLiteCmd(t *testing.T, db, sql string, pre ...string) string {
	t.Helper()
	// Every shell statement commits, and on the z/OS test host a commit waits 70 to 150 ms
	// for the disk. These tests compare answers and file contents, never crash behaviour, so
	// the shell runs without fsync. A caller's own pragmas follow this one and can override it.
	args := []string{"-batch", "-noheader", "-cmd", "PRAGMA synchronous=OFF"}
	for _, p := range pre {
		args = append(args, "-cmd", p)
	}
	args = append(args, db)
	cmd := exec.Command(sqliteCLI(t), args...)
	cmd.Stdin = strings.NewReader(sql)
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), "no such module: fts5") {
		// The oracle lacks FTS5, so a differential comparison cannot be made. Set
		// SQLITE3 to a shell built with -DSQLITE_ENABLE_FTS5 to run these.
		t.Skip("the sqlite3 CLI has no FTS5; set SQLITE3 to a shell built with -DSQLITE_ENABLE_FTS5")
	}
	if err != nil {
		t.Fatalf("SQLite CLI: %v\n%s", err, out)
	}
	// z/OS tags a file created by the C shell as text. Retag it so the Go
	// engine can open the same fixture.
	if _, err := os.Stat(db); err == nil {
		_ = prepareDBFile(db)
	}
	return string(out)
}

var (
	oracleVerOnce sync.Once
	oracleVer     [3]int
)

func oracleVersion(t *testing.T) [3]int {
	t.Helper()
	oracleVerOnce.Do(func() {
		out, err := exec.Command(sqliteCLI(t), "-version").Output()
		if err != nil {
			return
		}
		parts := strings.Fields(string(out))
		if len(parts) == 0 {
			return
		}
		for i, p := range strings.Split(parts[0], ".") {
			if i >= 3 {
				break
			}
			n, _ := strconv.Atoi(p)
			oracleVer[i] = n
		}
	})
	return oracleVer
}

func oracleAtLeast(t *testing.T, major, minor int) bool {
	v := oracleVersion(t)
	return v[0] > major || v[0] == major && v[1] >= minor
}

var (
	probeCompileOnce sync.Once
	probeCompileOpts map[string]bool
)

// oracleHasCompileOption reports whether the C shell was built with a compile option.
// EXPLAIN bytecode depends on a few of them, so comparisons can gate those shapes.
func oracleHasCompileOption(t *testing.T, name string) bool {
	t.Helper()
	probeCompileOnce.Do(func() {
		out, _ := exec.Command(sqliteCLI(t), ":memory:", "PRAGMA compile_options;").CombinedOutput()
		probeCompileOpts = make(map[string]bool)
		for _, line := range strings.Split(string(out), "\n") {
			probeCompileOpts[strings.TrimSpace(line)] = true
		}
	})
	return probeCompileOpts[name]
}

// oracleFTS5 reports whether the C shell can build a full text table, so a
// differential test skips instead of failing when the oracle lacks the module.
// Set SQLITE3 to a shell built with FTS5 to run them.
func oracleFTS5(t *testing.T) bool {
	t.Helper()
	probeFTSOnce.Do(func() {
		out, _ := exec.Command(sqliteCLI(t), ":memory:", "CREATE VIRTUAL TABLE x USING fts5('a');").CombinedOutput()
		probeFTSOK = !strings.Contains(string(out), "no such module") && !strings.Contains(string(out), "syntax error")
	})
	if !probeFTSOK {
		t.Skip("the sqlite3 CLI has no FTS5; set SQLITE3 to a shell built with -DSQLITE_ENABLE_FTS5")
	}
	return probeFTSOK
}

var (
	probeFTSOnce sync.Once
	probeFTSOK   bool
)

func oracleHasModule(t *testing.T, name string) bool {
	t.Helper()
	out, _ := exec.Command(sqliteCLI(t), ":memory:", "CREATE VIRTUAL TABLE x USING "+name+"('x');").CombinedOutput()
	return !strings.Contains(string(out), "no such module")
}

func TestCreateInsertRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	if _, err := db.CreateTable("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c BLOB)"); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		a int64
		b string
		c []byte
	}{
		{1, "one", []byte{0, 1, 2}},
		{2, "it's two", nil},
		{3, "", []byte("blob")},
	}
	for _, r := range rows {
		if _, err := db.Insert("t", Int(r.a), Text(r.b), Blob(r.c)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,length(c),hex(c) FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") {
		t.Fatalf("integrity: %s", out)
	}
	if !strings.Contains(out, "1|one|3|000102") {
		t.Fatalf("sqlite output:\n%s", out)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := db.ScanTable(tab, func(rowid int64, vals []Value) error {
		got = append(got, vals[0].Text(db.Encoding())+"|"+vals[1].Text(db.Encoding()))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[1] != "|it's two" {
		t.Fatalf("scan: %#v", got)
	}
}

func TestOverflowAndSchemaSplit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "b.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	if _, err := db.CreateTable("CREATE TABLE big(id INTEGER PRIMARY KEY, body TEXT)"); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("0123456789abcdef", 20000)
	if _, err := db.Insert("big", Int(7), Text(body)); err != nil {
		t.Fatal(err)
	}
	// Force the schema table root to split.
	for i := 0; i < 300; i++ {
		if _, err := db.CreateTable("CREATE TABLE t" + strconvI(i) + "(x)"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT length(body) FROM big; SELECT count(*) FROM sqlite_schema WHERE type='table';")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "320000") {
		t.Fatalf("sqlite output:\n%s", out)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tab, err := db.Table("big")
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.ScanTable(tab, func(rowid int64, vals []Value) error {
		n = len(vals[1].Text(db.Encoding()))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n != len(body) {
		t.Fatalf("body length %d want %d", n, len(body))
	}
}

func strconvI(i int) string {
	var b [20]byte
	p := len(b)
	if i == 0 {
		return "0"
	}
	for i > 0 {
		p--
		b[p] = byte('0' + i%10)
		i /= 10
	}
	return string(b[p:])
}

func TestReadExistingSQLite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.db")
	runSQLite(t, path, `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL);
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<500)
  INSERT INTO t SELECT x, 'row-'||x, x/10.0 FROM n;
CREATE INDEX ti ON t(b);
CREATE VIEW tv AS SELECT a,b FROM t WHERE a<3;
CREATE TRIGGER tr AFTER INSERT ON t BEGIN UPDATE t SET b=upper(b) WHERE rowid=new.rowid; END;
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	if !tab.ColumnsOK || tab.RowidAlias != 0 {
		t.Fatalf("schema: %#v", tab)
	}
	count := 0
	var last string
	if err := db.ScanTable(tab, func(rowid int64, vals []Value) error {
		count++
		last = vals[1].Text(db.Encoding())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count != 500 || last != "row-500" {
		t.Fatalf("count=%d last=%q", count, last)
	}
}

func TestRollbackAndExec(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "d.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES (1,'x'),(2,'y');"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Insert("t", Int(3), Text("z")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "SELECT count(*),max(a) FROM t;")
	if strings.TrimSpace(out) != "2|2" {
		t.Fatalf("after rollback: %q", out)
	}
	if _, err := os.Stat(path + "-journal"); !os.IsNotExist(err) {
		t.Fatalf("journal left behind: %v", err)
	}
	var buf bytes.Buffer
	if err := db.Dump(&buf, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `INSERT INTO "t" VALUES(1,'x');`) {
		t.Fatalf("dump:\n%s", buf.String())
	}
}
