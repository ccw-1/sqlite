package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestExpressionFidelity compares expressions whose edge cases the two engines are easy to
// get subtly different: hexadecimal literals (added in SQLite 3.46), abs() of the smallest
// integer, unicode() of an empty string, and sqlite_offset of something that is not a column
// of a table b-tree.
func TestExpressionFidelity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fx.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a)")
	mustExecT(t, db, "INSERT INTO t VALUES(1),(2)")
	// sqlite_offset() is compiled out of a build without SQLITE_ENABLE_OFFSET_SQL_FUNC, so
	// those two cases are only compared where the oracle has it.
	offsetExprs := oracleHasFunction(t, "sqlite_offset(1)")
	exprs := []string{
		"0x1F600", "0x10", "0xFF", "-0x10", "0x7FFFFFFFFFFFFFFF",
		"typeof(0x10)", "typeof(0x8000000000000000)",
		"0x8000000000000000", "0xFFFFFFFFFFFFFFFF", "0x000FFFFFFFFFFFFFFFF",
		"unicode(char(0x1F600))", "char(0x41)",
		"abs(-9223372036854775808)", "abs(-1)", "abs(-1.5)",
		"unicode('')", "unicode('A')", "typeof(unicode(''))",
		"sqlite_offset(1)", "typeof(sqlite_offset(1))",
	}
	for _, e := range exprs {
		if !offsetExprs && strings.Contains(e, "sqlite_offset") {
			continue
		}
		q := "SELECT " + e
		cVal, cErr := runSQLiteOrError(t, path, q+";\n")
		rows, err := db.Query(q)
		oursOK := err == nil
		cOK := cErr == ""
		if oursOK != cOK {
			t.Errorf("%s: ours ok=%v (%v), C ok=%v", e, oursOK, err, cOK)
			continue
		}
		if !cOK {
			continue
		}
		got := strings.TrimSpace(rowsTextSQLite(collect(t, rows)))
		if want := strings.TrimSpace(cVal); got != want {
			t.Errorf("%s: ours %q, C %q", e, got, want)
		}
	}
	// A literal longer than 64 bits is an error in both engines.
	if _, err := db.Query("SELECT 0x10000000000000000"); err == nil {
		t.Errorf("a 65-bit hex literal was accepted")
	} else if !strings.Contains(err.Error(), "hex literal too big") {
		t.Errorf("the message does not say what is wrong: %v", err)
	}
	// Hex literals work in a WHERE clause and as inserted values.
	mustExecT(t, db, "CREATE TABLE h(a)")
	mustExecT(t, db, "INSERT INTO h VALUES(0x10),(0x20),(0x30)")
	if got := trimRows(queryText(t, db, "SELECT a FROM h WHERE a >= 0x20 ORDER BY a")); got != "32\n48" {
		t.Errorf("hex literal in a WHERE clause: %q", got)
	}
}
