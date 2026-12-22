package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// The schema introspection pragmas must answer what the C library answers for a
// schema with generated columns, WITHOUT ROWID, STRICT, AUTOINCREMENT, collations,
// partial and expression indexes.
func TestPragmaSchemaAudit(t *testing.T) {
	schema := `CREATE TABLE p(id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT UNIQUE);
CREATE TABLE c(id INTEGER PRIMARY KEY, pid INT REFERENCES p(id) ON DELETE CASCADE, v TEXT COLLATE NOCASE, g INT GENERATED ALWAYS AS (id*2) VIRTUAL);
CREATE INDEX c_v ON c(v);
CREATE UNIQUE INDEX c_pv ON c(pid, v);
CREATE INDEX c_p ON c(v) WHERE pid > 0;
CREATE INDEX c_e ON c(lower(v));
CREATE TABLE w(k TEXT PRIMARY KEY, n INT) WITHOUT ROWID;
CREATE TABLE s(a INT, b TEXT) STRICT;`
	dir := t.TempDir()
	ourPath := filepath.Join(dir, "o.db")
	oraPath := filepath.Join(dir, "c.db")
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("ours: %v", err)
	}
	db.Close()
	runSQLite(t, oraPath, schema)
	probes := []string{
		"PRAGMA table_info(c)",
		"PRAGMA table_xinfo(c)",
		"PRAGMA table_info(w)",
		"PRAGMA index_list(c)",
		"PRAGMA index_info(c_pv)",
		"PRAGMA index_xinfo(c_e)",
		"PRAGMA foreign_key_list(c)",
		"PRAGMA table_list",
		"PRAGMA table_info(s)",
		"PRAGMA index_list(w)",
		"PRAGMA index_info(sqlite_autoindex_w_1)",
	}
	ours, err := Open(ourPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ours.Close()
	for _, q := range probes {
		a := strings.TrimSpace(queryText(t, ours, q))
		b := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		if q == "PRAGMA table_list" {
			// The C library lists table_list in hash order, which is arbitrary.
			a, b = sortedLines(a), sortedLines(b)
		}
		if a != b {
			t.Errorf("%s\n ours: %q\n C:    %q", q, a, b)
		}
	}
}
