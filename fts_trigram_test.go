package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestFTSTrigram(t *testing.T) {
	if !oracleHasModule(t, "fts5") {
		t.Skip("oracle has no fts5 module")
	}
	setup := `CREATE VIRTUAL TABLE tr USING fts5(a, tokenize=trigram);
CREATE VIRTUAL TABLE cs USING fts5(a, tokenize="trigram case_sensitive 1");
CREATE VIRTUAL TABLE rd USING fts5(a, tokenize="trigram remove_diacritics 1");
INSERT INTO tr VALUES ('hello world'),('abcdef'),('a b c'),('café'),('ÄBC');
INSERT INTO cs VALUES ('ABC'),('abc');
INSERT INTO rd VALUES ('café');
`
	queries := []string{
		"SELECT 'ell', rowid FROM tr WHERE tr MATCH 'ell'",
		"SELECT 'abcd', rowid FROM tr WHERE tr MATCH 'abcd'",
		"SELECT 'abc', rowid FROM tr WHERE tr MATCH 'abc' ORDER BY rowid",
		"SELECT 'prefix', rowid FROM tr WHERE tr MATCH 'abc*'",
		"SELECT 'short', rowid FROM tr WHERE tr MATCH 'ab'",
		"SELECT 'quoted-space', rowid FROM tr WHERE tr MATCH '\"a b\"'",
		"SELECT 'quoted-space2', rowid FROM tr WHERE tr MATCH '\" b \"'",
		"SELECT 'cafe', rowid FROM tr WHERE tr MATCH 'cafe'",
		"SELECT 'café', rowid FROM tr WHERE tr MATCH 'café'",
		"SELECT 'upper', rowid FROM tr WHERE tr MATCH 'ÄBC'",
		"SELECT 'hl', highlight(tr, 0, '[', ']') FROM tr WHERE tr MATCH 'abcd'",
		"SELECT 'hl2', highlight(tr, 0, '[', ']') FROM tr WHERE tr MATCH 'hello'",
		"SELECT 'sn', snippet(tr, 0, '[', ']', '..', 4) FROM tr WHERE tr MATCH 'world'",
		"SELECT 'cs-lower', rowid FROM cs WHERE cs MATCH 'abc'",
		"SELECT 'cs-upper', rowid FROM cs WHERE cs MATCH 'ABC'",
		"SELECT 'rd-cafe', rowid FROM rd WHERE rd MATCH 'cafe'",
		"SELECT 'bm', printf('%.6f', bm25(tr)) FROM tr WHERE tr MATCH 'abcd'",
	}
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
	runSQLite(t, oraPath, setup)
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
}

func TestFTSTrigramWindows(t *testing.T) {
	tk, err := ftsParseTokenizerSpec("trigram")
	if err != nil {
		t.Fatal(err)
	}
	toks := tk.spans("café")
	if len(toks) != 2 || toks[0].word != "caf" || toks[1].word != "afé" {
		t.Fatalf("windows: %+v", toks)
	}
	if toks[0].start != 0 || toks[1].end != len("café") {
		t.Fatalf("offsets: %+v", toks)
	}
	tk2, err := ftsParseTokenizerSpec("trigram remove_diacritics 1")
	if err != nil {
		t.Fatal(err)
	}
	toks = tk2.spans("café")
	if toks[1].word != "afe" {
		t.Fatalf("diacritics: %+v", toks)
	}
}
