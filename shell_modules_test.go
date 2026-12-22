package sqlite

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestFSDir(t *testing.T) {
	if _, err := os.Stat("/tmp"); err != nil {
		t.Skip("no /tmp")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "b.txt"), []byte("bye"), 0o600); err != nil {
		t.Fatal(err)
	}
	ourPath := filepath.Join(t.TempDir(), "ours.db")
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The C fsdir gained the level column in 3.50; older shells are skipped.
	if oracleAtLeast(t, 3, 50) {
		oraPath := filepath.Join(t.TempDir(), "oracle.db")
		runSQLite(t, oraPath, "SELECT 1;\n")
		queries := []string{
			"SELECT name, mode, mtime, length(data), level FROM fsdir('" + dir + "') ORDER BY name",
			"SELECT name, level, quote(data) FROM fsdir('a.txt', '" + dir + "')",
			"SELECT count(*) FROM fsdir('" + filepath.Join(dir, "a.txt") + "')",
		}
		for _, q := range queries {
			want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
			rows, err := db.Query(q)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			got := strings.TrimSpace(rowsText(collect(t, rows)))
			if got != want {
				t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
			}
		}
	}
	rows, err := db.Query("SELECT name, level, length(data) FROM fsdir('" + dir + "') ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	out := strings.TrimSpace(rowsText(collect(t, rows)))
	if !strings.Contains(out, "a.txt|2|5") || !strings.Contains(out, "sub/b.txt|3|3") {
		t.Fatalf("fsdir rows:\n%s", out)
	}
	if _, err := db.Query("SELECT * FROM fsdir('/nonexistent-xyz-123')"); err == nil {
		t.Fatal("a missing path should fail")
	}
}

func TestTablesUsed(t *testing.T) {
	setup := `CREATE TABLE t1(a,b);
CREATE TABLE t2(c);
CREATE VIEW v1 AS SELECT * FROM t2;
CREATE VIRTUAL TABLE ft USING fts5(x);
`
	ourPath := filepath.Join(t.TempDir(), "ours.db")
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	oraPath := filepath.Join(t.TempDir(), "oracle.db")
	if !oracleAtLeast(t, 3, 50) {
		// The C shell before 3.50 has no tables_used module; check this engine
		// only.
		rows, err := db.Query("SELECT type, schema, name, wr FROM tables_used('SELECT * FROM t1, t2')")
		if err != nil {
			t.Fatal(err)
		}
		out := strings.TrimSpace(rowsText(collect(t, rows)))
		if !strings.Contains(out, "t1|0") || !strings.Contains(out, "t2|0") {
			t.Fatalf("tables_used rows:\n%s", out)
		}
		return
	}
	runSQLite(t, oraPath, setup)
	queries := []string{
		"SELECT type, schema, name, wr FROM tables_used('SELECT * FROM v1, t1')",
		"SELECT type, schema, name, wr FROM tables_used('SELECT * FROM t1, t2')",
		"SELECT type, schema, name, wr FROM tables_used('WITH c AS (SELECT * FROM t1) SELECT * FROM c, t2')",
		"SELECT type, schema, name, wr FROM tables_used('SELECT * FROM ft')",
		"SELECT type, schema, name, wr FROM tables_used('UPDATE t1 SET a=(SELECT c FROM t2)')",
		"SELECT count(*) FROM tables_used('SELECT 1')",
		"SELECT type, schema, name, wr FROM tables_used('INSERT INTO t2 SELECT a FROM t1')",
		"SELECT type, schema, name, wr FROM tables_used('DELETE FROM t1 WHERE a IN (SELECT c FROM t2)')",
	}
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		// The C row order follows its VDBE program; compare sorted sets.
		got = sortedText(got)
		want = sortedText(want)
		if got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	// Rowids differ (C uses VDBE counters); ours are sequential.
	rows, err := db.Query("SELECT rowid, name FROM tables_used('SELECT * FROM t1, t2')")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		names = append(names, rows.Values()[1].Text(EncUTF8))
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "t1,t2" {
		t.Fatalf("names %v", names)
	}
}

// sortedText sorts the lines of a query result for an order independent
// comparison.
func sortedText(s string) string {
	lines := strings.Split(s, "\n")
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}
