package sqlite

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// sqlite_offset returns the file offset of a row's record payload, exactly as
// the C library does; the column argument only selects a row from a table.
func TestSQLiteOffsetMatchesC(t *testing.T) {
	// The reference build may omit SQLITE_ENABLE_OFFSET_SQL_FUNC.
	if !oracleHasFunction(t, "sqlite_offset(1)") {
		t.Skip("the reference SQLite lacks sqlite_offset")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "c.db")
	runSQLite(t, path, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT);\n"+
		"INSERT INTO t VALUES(1,'hello',42),(2,'world!',7),(3,NULL,NULL);\n"+
		"CREATE TABLE big(x TEXT);\n"+
		"INSERT INTO big VALUES(printf('%.20000c','a'));\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		"SELECT sqlite_offset(b) FROM t WHERE a=1",
		"SELECT sqlite_offset(c) FROM t WHERE a=1",
		"SELECT sqlite_offset(b) FROM t WHERE a=2",
		"SELECT sqlite_offset(a) FROM t WHERE a=1",
		"SELECT sqlite_offset(x) FROM big",
		"SELECT sqlite_offset(1)",
		"SELECT sqlite_offset(b) FROM t ORDER BY a",
	} {
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got := queryText(t, db, q); got != want {
			t.Errorf("%s: got %q want %q", q, got, want)
		}
	}
}

// On a file this engine wrote the offsets are its own, but they must point at
// the record: decoding the header length there yields the record length, and a
// table without a rowid has no such offset.
func TestSQLiteOffsetOwnFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "o.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'hello'),(2,'world')")
	offs := queryText(t, db, "SELECT sqlite_offset(b) FROM t ORDER BY a")
	db.Close()
	lines := strings.Split(offs, "\n")
	if len(lines) != 2 {
		t.Fatalf("offsets: %q", offs)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range lines {
		var off int64
		if _, err := fmtSscan(line, &off); err != nil {
			t.Fatalf("offset %q: %v", line, err)
		}
		if off <= 0 || off >= int64(len(data)) {
			t.Fatalf("offset %d outside the file", off)
		}
		// The byte at the offset starts the record header length.
		hdr, _, ok := decodeVarint(data[off:])
		if !ok || hdr <= 0 {
			t.Fatalf("no record header at %d", off)
		}
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	// A WITHOUT ROWID table's rows are not in a table b-tree.
	mustExecT(t, db2, "CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID")
	mustExecT(t, db2, "INSERT INTO w VALUES('a',1)")
	if got := queryText(t, db2, "SELECT quote(sqlite_offset(v)) FROM w"); got != "NULL" {
		t.Fatalf("without rowid offset: %q", got)
	}
}

func fmtSscan(s string, v *int64) (int, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	*v = n
	return 1, err
}

// oracleHasFunction reports whether the C shell knows a function, by running a
// probe statement and looking at the exit status.
func oracleHasFunction(t *testing.T, expr string) bool {
	t.Helper()
	cmd := exec.Command(sqliteCLI(t), "-batch", "-noheader", ":memory:")
	cmd.Stdin = strings.NewReader("SELECT " + expr + ";")
	if err := cmd.Run(); err != nil {
		return false
	}
	return true
}
