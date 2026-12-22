package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestFTS4Aux(t *testing.T) {
	if !oracleHasModule(t, "fts4") {
		t.Skip("oracle has no fts4 module")
	}
	setup := `CREATE VIRTUAL TABLE f USING fts4(a, b);
INSERT INTO f VALUES('x y x','x'),('y z','z z'),('x','y');
CREATE VIRTUAL TABLE v USING fts4aux(f);
`
	// This engine cannot create an fts4 table (its shadow layout is not the C library's),
	// so the fixture is built by the C library and both sides read that one file.
	path := filepath.Join(t.TempDir(), "aux.db")
	runSQLite(t, path, setup)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT term, col, documents, occurrences FROM v ORDER BY term, col",
		"SELECT count(*), min(rowid), max(rowid) FROM v",
		"SELECT term, documents, occurrences FROM v WHERE col='*' ORDER BY term",
		"SELECT term, documents FROM v WHERE col=0 ORDER BY term",
		"SELECT rowid, term, col FROM v ORDER BY rowid LIMIT 5",
	}
	if oracleAtLeast(t, 3, 56) {
		// The 3.56 fts4aux virtual table no longer exposes rowid.
		queries = []string{
			"SELECT term, col, documents, occurrences FROM v ORDER BY term, col",
			"SELECT term, documents, occurrences FROM v WHERE col='*' ORDER BY term",
			"SELECT term, documents FROM v WHERE col=0 ORDER BY term",
		}
	}
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
			continue
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		if got != want {
			t.Errorf("%s:\nours:\n%s\nC:\n%s", q, got, want)
		}
	}
}

func TestFTS3Tokenize(t *testing.T) {
	if !oracleHasModule(t, "fts3") {
		t.Skip("oracle has no fts3 module")
	}
	setup := `CREATE VIRTUAL TABLE s USING fts3tokenize('simple');
CREATE VIRTUAL TABLE u USING fts3tokenize('unicode61');
CREATE VIRTUAL TABLE p USING fts3tokenize('porter');
INSERT INTO s VALUES('unused');
`
	_ = setup
	// The tokenizer modules take their input from the WHERE clause, so each
	// statement runs on its own schema objects.
	ourPath := filepath.Join(t.TempDir(), "ours.db")
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, sql := range []string{
		"CREATE VIRTUAL TABLE s USING fts3tokenize('simple')",
		"CREATE VIRTUAL TABLE u USING fts3tokenize('unicode61')",
		"CREATE VIRTUAL TABLE p USING fts3tokenize('porter')",
	} {
		if _, err := db.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	oraPath := filepath.Join(t.TempDir(), "oracle.db")
	for _, sql := range []string{
		"CREATE VIRTUAL TABLE s USING fts3tokenize('simple')",
		"CREATE VIRTUAL TABLE u USING fts3tokenize('unicode61')",
		"CREATE VIRTUAL TABLE p USING fts3tokenize('porter')",
	} {
		runSQLite(t, oraPath, sql+";\n")
	}
	queries := []string{
		"SELECT token, start, end, position FROM s WHERE input='Hello, WORLD café x1'",
		"SELECT token, start, end, position FROM u WHERE input='Hello, WORLD café x1'",
		"SELECT token, start, end, position FROM p WHERE input='running runners easily'",
		"SELECT count(*) FROM s WHERE input=''",
		"SELECT token FROM s WHERE input = 'a-b_c'",
		"SELECT token, position FROM s WHERE 'one two' = input",
		"SELECT rowid, token FROM s WHERE input='a b'",
	}
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	// Without an input constraint there are no rows.
	rows, err := db.Query("SELECT count(*) FROM s")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "0" {
		t.Fatalf("unconstrained tokenizer rows: %q", got)
	}
	// An unknown tokenizer is rejected.
	if _, err := db.Exec("CREATE VIRTUAL TABLE bad USING fts3tokenize('icu')"); err == nil {
		t.Fatal("icu tokenizer should be refused")
	}
}

func TestStmtRand(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "r.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT typeof(stmtrand()), stmtrand() BETWEEN 0 AND 2147483647, stmtrand() <> stmtrand()")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "integer|1|1" {
		t.Fatalf("stmtrand: %q", got)
	}
}
