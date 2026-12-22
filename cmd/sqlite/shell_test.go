package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ccw-1/sqlite"
)

// run drives the shell over a script and returns what it printed.
func run(t *testing.T, db *sqlite.DB, script string) string {
	t.Helper()
	var out bytes.Buffer
	if err := runShell(db, strings.NewReader(script), &out, false); err != nil {
		t.Fatalf("shell: %v", err)
	}
	return out.String()
}

func newTestDB(t *testing.T) *sqlite.DB {
	t.Helper()
	db, err := sqlite.Create(filepath.Join(t.TempDir(), "s.db"), sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestShellModes(t *testing.T) {
	db := newTestDB(t)
	if out := run(t, db, "CREATE TABLE t(a INT, b TEXT);\n"+
		"INSERT INTO t VALUES(1,'x'),(2,'y'),(3,NULL);\n"+
		"SELECT * FROM t;\n"); out != "1|x\n2|y\n3|\n" {
		t.Fatalf("list mode: %q", out)
	}
	if out := run(t, db, ".headers on\n.mode column\nSELECT * FROM t;\n"); !strings.HasPrefix(out, "a  b\n") || !strings.Contains(out, "1  x") {
		t.Fatalf("column mode: %q", out)
	}
	if out := run(t, db, ".mode csv\nSELECT * FROM t;\n"); out != "1,x\n2,y\n3,\n" {
		t.Fatalf("csv mode: %q", out)
	}
	if out := run(t, db, ".mode json\nSELECT a FROM t WHERE a=1;\n"); out != "[{\"a\":\"1\"}]\n" {
		t.Fatalf("json mode: %q", out)
	}
	if out := run(t, db, ".mode line\nSELECT a, b FROM t WHERE a=2;\n"); out != "a = 2\nb = y\n" {
		t.Fatalf("line mode: %q", out)
	}
	if out := run(t, db, ".mode insert\nSELECT a, b FROM t WHERE a=1;\n"); !strings.Contains(out, "INSERT INTO t VALUES(1,x);") {
		t.Fatalf("insert mode: %q", out)
	}
}

func TestShellDotCommands(t *testing.T) {
	db := newTestDB(t)
	run(t, db, "CREATE TABLE t(a INT);\nCREATE INDEX i ON t(a);\nINSERT INTO t VALUES(1);\n"+
		"CREATE TABLE u(b TEXT);\n")
	if out := run(t, db, ".tables\n"); !strings.Contains(out, "t") || !strings.Contains(out, "u") {
		t.Fatalf(".tables: %q", out)
	}
	if out := run(t, db, ".schema t\n"); !strings.Contains(out, "CREATE TABLE t(a INT);") || strings.Contains(out, "CREATE TABLE u") {
		t.Fatalf(".schema t: %q", out)
	}
	if out := run(t, db, ".schema\n"); !strings.Contains(out, "CREATE INDEX i") {
		t.Fatalf(".schema: %q", out)
	}
	out := run(t, db, ".dump\n")
	for _, want := range []string{"CREATE TABLE t(a INT);", "INSERT INTO \"t\" VALUES(1);", "CREATE TABLE u(b TEXT);"} {
		if !strings.Contains(out, want) {
			t.Fatalf(".dump missing %q:\n%s", want, out)
		}
	}
	if out := run(t, db, ".changes on\nUPDATE t SET a=2;\n"); !strings.Contains(out, "changes: 1") {
		t.Fatalf(".changes: %q", out)
	}
	if out := run(t, db, ".mode\n"); !strings.Contains(out, "list") {
		t.Fatalf(".mode: %q", out)
	}
	if out := run(t, db, ".nosuchcommand\n"); !strings.Contains(out, "Unknown command") {
		t.Fatalf("unknown command: %q", out)
	}
	if out := run(t, db, ".help\n"); !strings.Contains(out, ".dump") {
		t.Fatalf(".help: %q", out)
	}
}

func TestShellReadAndQuit(t *testing.T) {
	db := newTestDB(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "script.sql")
	if err := writeFile(file, "CREATE TABLE r(x INT);\nINSERT INTO r VALUES(7);\n"); err != nil {
		t.Fatal(err)
	}
	out := run(t, db, ".read "+file+"\nSELECT x FROM r;\n")
	if out != "7\n" {
		t.Fatalf(".read: %q", out)
	}
	out = run(t, db, "SELECT 1;\n.quit\nSELECT 2;\n")
	if out != "1\n" {
		t.Fatalf(".quit: %q", out)
	}
}

func TestShellMultiLineStatement(t *testing.T) {
	db := newTestDB(t)
	out := run(t, db, "CREATE TABLE t(a INT, b INT);\nINSERT INTO t\n  VALUES(1, 2);\n"+
		"SELECT\n  a,\n  b\nFROM t;\n")
	if out != "1|2\n" {
		t.Fatalf("multi line: %q", out)
	}
	if !statementComplete("SELECT 1;") || statementComplete("SELECT 'a;'") || statementComplete("SELECT 1") {
		t.Fatalf("statementComplete is wrong")
	}
}

func TestShellScriptAndErrors(t *testing.T) {
	db := newTestDB(t)
	var out, errOut bytes.Buffer
	code := runScript(db, "CREATE TABLE t(a);\nINSERT INTO t VALUES(1);\nSELECT a FROM t;\nSELECT nope FROM t;", &out, &errOut)
	if code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	if out.String() != "1\n" {
		t.Fatalf("script output: %q", out.String())
	}
	if !strings.Contains(errOut.String(), "nope") {
		t.Fatalf("error output: %q", errOut.String())
	}
}

func writeFile(path, text string) error {
	return os.WriteFile(path, []byte(text), 0o644)
}

func TestShellImport(t *testing.T) {
	db := newTestDB(t)
	dir := t.TempDir()
	// Pipe separated files are the shell's default.
	pipeFile := filepath.Join(dir, "p.txt")
	if err := writeFile(pipeFile, "a|1\nb|2\n"); err != nil {
		t.Fatal(err)
	}
	out := run(t, db, ".import "+pipeFile+" p\nSELECT c0, c1 FROM p;\n")
	if !strings.Contains(out, "2 rows imported") || !strings.Contains(out, "a|1") {
		t.Fatalf(".import pipes: %q", out)
	}
	// A CSV file with a header creates the named columns.
	csvFile := filepath.Join(dir, "c.csv")
	if err := writeFile(csvFile, "name,qty\nwidget,3\n\"with, comma\",4\n"); err != nil {
		t.Fatal(err)
	}
	out = run(t, db, ".import --csv --headers "+csvFile+" items\nSELECT name, qty FROM items ORDER BY rowid;\n")
	if !strings.Contains(out, "2 rows imported") || !strings.Contains(out, "widget|3") || !strings.Contains(out, "with, comma|4") {
		t.Fatalf(".import csv: %q", out)
	}
	if out := run(t, db, ".schema items\n"); !strings.Contains(out, `CREATE TABLE "items"("name" TEXT, "qty" TEXT);`) {
		t.Fatalf(".schema after import: %q", out)
	}
	// --skip drops the first lines and the width follows the widest row.
	skipFile := filepath.Join(dir, "s.txt")
	if err := writeFile(skipFile, "header\n1|2|3\n4|5\n"); err != nil {
		t.Fatal(err)
	}
	out = run(t, db, ".import --skip 1 "+skipFile+" sk\nSELECT c0, c1, c2 FROM sk ORDER BY rowid;\n")
	if !strings.Contains(out, "1|2|3") || !strings.Contains(out, "4|5|") {
		t.Fatalf(".import --skip: %q", out)
	}
	// A missing file is reported and the shell keeps going.
	if out := run(t, db, ".import /no/such/file t\n"); !strings.Contains(out, "Error:") {
		t.Fatalf("missing file: %q", out)
	}
}

func TestShellBackupRestore(t *testing.T) {
	db := newTestDB(t)
	dir := t.TempDir()
	run(t, db, "CREATE TABLE t(a INT);\nINSERT INTO t VALUES(1),(2);\n")
	backup := filepath.Join(dir, "b.db")
	out := run(t, db, ".backup "+backup+"\n")
	if !strings.Contains(out, "backup written") {
		t.Fatalf(".backup: %q", out)
	}
	// The copy is a database of its own.
	src, err := sqlite.Open(backup)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := src.Query("SELECT count(*) FROM t")
	if err != nil {
		src.Close()
		t.Fatal(err)
	}
	var n int64
	for rows.Next() {
		n = rows.Values()[0].Int
	}
	rows.Close()
	src.Close()
	if n != 2 {
		t.Fatalf("backup holds %d rows, want 2", n)
	}
	// Restoring into an empty database brings the schema and rows back.
	other := newTestDB(t)
	out = run(t, other, ".restore "+backup+"\nSELECT * FROM t ORDER BY a;\n")
	if !strings.Contains(out, "restored from") || !strings.Contains(out, "1\n2") {
		t.Fatalf(".restore: %q", out)
	}
}

func TestShellQuoteModeAndWidths(t *testing.T) {
	db := newTestDB(t)
	run(t, db, "CREATE TABLE t(a INT, b TEXT);\nINSERT INTO t VALUES(1,'x'),(2,NULL);\n")
	out := run(t, db, ".mode quote\nSELECT a, b FROM t;\n")
	if !strings.Contains(out, "1  'x'") || !strings.Contains(out, "2  NULL") {
		t.Fatalf("quote mode: %q", out)
	}
	// A negative width aligns the column to the right.
	out = run(t, db, ".mode column\n.width -6 4\nSELECT a, b FROM t;\n")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("widths output: %q", out)
	}
	if !strings.HasPrefix(lines[0], "     1") {
		t.Fatalf("right aligned column: %q", lines[0])
	}
}

func TestShellShellCommand(t *testing.T) {
	db := newTestDB(t)
	out := run(t, db, ".shell echo shell-ran\n")
	if !strings.Contains(out, "shell-ran") {
		t.Fatalf(".shell: %q", out)
	}
	if out := run(t, db, ".shell /no/such/program\n"); !strings.Contains(out, "Error:") {
		t.Fatalf(".shell failure: %q", out)
	}
}
