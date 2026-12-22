package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// ftsFoldHash returns the FNV-1a hash of the folded code points 32..0xFFFF.
// The expected values were produced by the C fts5 code so a change in the
// folding or diacritic tables fails the test.
func ftsFoldHash(mode int) uint64 {
	h := uint64(1469598103934665603)
	for c := rune(32); c <= 0xFFFF; c++ {
		v := ftsFoldCase(c)
		if mode > 0 {
			v = ftsRemoveDiacritic(v, mode == 2)
		}
		u := uint32(v)
		for b := 0; b < 4; b++ {
			h ^= uint64((u >> (8 * b)) & 0xff)
			h *= 1099511628211
		}
	}
	return h
}

func TestFTSFoldParity(t *testing.T) {
	cases := []struct {
		mode int
		want uint64
	}{
		{0, 0xc21e61cb6fbf52b4},
		{1, 0x3b5895d8c562e78d},
		{2, 0x5a7abbdf2e9ae48d},
	}
	for _, c := range cases {
		if got := ftsFoldHash(c.mode); got != c.want {
			t.Errorf("fold mode %d: %016x, want %016x", c.mode, got, c.want)
		}
	}
}

func TestFTSTokenizers(t *testing.T) {
	if !oracleHasModule(t, "fts5") {
		t.Skip("oracle has no fts5 module")
	}
	setup := `CREATE VIRTUAL TABLE d USING fts5(a);
CREATE VIRTUAL TABLE z USING fts5(a, tokenize='unicode61 remove_diacritics 0');
CREATE VIRTUAL TABLE two USING fts5(a, tokenize='unicode61 remove_diacritics 2');
CREATE VIRTUAL TABLE asc USING fts5(a, tokenize=ascii);
CREATE VIRTUAL TABLE tc USING fts5(a, tokenize="unicode61 tokenchars '_'");
INSERT INTO d VALUES ('café naïve Ärger Σίσυφος İstanbul Øresund Ǖber foo_bar');
INSERT INTO z VALUES ('café naïve Ärger');
INSERT INTO two VALUES ('café Ǖber Ǟrger');
INSERT INTO asc VALUES ('Ärger café');
INSERT INTO tc VALUES ('foo_bar foo');
`
	queries := []string{
		"SELECT 'd-cafe', rowid FROM d WHERE d MATCH 'cafe'",
		"SELECT 'd-café', rowid FROM d WHERE d MATCH 'café'",
		"SELECT 'd-naive', rowid FROM d WHERE d MATCH 'naive'",
		"SELECT 'd-arger', rowid FROM d WHERE d MATCH 'arger'",
		"SELECT 'd-ARGER', rowid FROM d WHERE d MATCH 'ARGER'",
		"SELECT 'd-greek', rowid FROM d WHERE d MATCH 'σίσυφος'",
		"SELECT 'd-greek-final', rowid FROM d WHERE d MATCH 'Σίσυφος'",
		"SELECT 'd-istanbul', rowid FROM d WHERE d MATCH 'istanbul'",
		"SELECT 'd-oresund-none', rowid FROM d WHERE d MATCH 'oresund'",
		"SELECT 'd-oresund-exact', rowid FROM d WHERE d MATCH 'Øresund'",
		"SELECT 'd-ubergone', rowid FROM d WHERE d MATCH 'uber'",
		"SELECT 'd-uber', rowid FROM d WHERE d MATCH 'Ǖber'",
		"SELECT 'z-cafe', rowid FROM z WHERE z MATCH 'cafe'",
		"SELECT 'z-cafe-exact', rowid FROM z WHERE z MATCH 'café'",
		"SELECT 'z-arger', rowid FROM z WHERE z MATCH 'arger'",
		"SELECT 'two-cafe', rowid FROM two WHERE two MATCH 'cafe'",
		"SELECT 'two-uber', rowid FROM two WHERE two MATCH 'uber'",
		"SELECT 'two-arger', rowid FROM two WHERE two MATCH 'arger'",
		"SELECT 'asc-arger', rowid FROM asc WHERE asc MATCH 'arger'",
		"SELECT 'asc-cafe-accent', rowid FROM asc WHERE asc MATCH 'café'",
		"SELECT 'asc-cafe', rowid FROM asc WHERE asc MATCH 'cafe'",
		"SELECT 'tc-foo-bar', rowid FROM tc WHERE tc MATCH 'foo_bar'",
		"SELECT 'tc-foo', rowid FROM tc WHERE tc MATCH 'foo'",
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
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		if got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}

func TestFTSTokenizerErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "err.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	bad := []string{
		"CREATE VIRTUAL TABLE e3 USING fts5(a, tokenize=nosuch)",
		"CREATE VIRTUAL TABLE e4 USING fts5(a, tokenize='unicode61 remove_diacritics 9')",
		"CREATE VIRTUAL TABLE e5 USING fts5(a, tokenize='porter porter')",
		"CREATE VIRTUAL TABLE e6 USING fts5(a, tokenize='porter remove_diacritics 0')",
		"CREATE VIRTUAL TABLE e7 USING fts5(a, tokenize='trigram tokenchars _')",
		"CREATE VIRTUAL TABLE e8 USING fts5(a, tokenize='trigram case_sensitive 1 remove_diacritics 1')",
		"CREATE VIRTUAL TABLE e9 USING fts5(a, tokenize='unicode61 case_sensitive 1')",
	}
	for _, sql := range bad {
		if _, err := db.Exec(sql); err == nil {
			t.Errorf("%s should fail", sql)
		}
	}
	for _, sql := range []string{
		"CREATE VIRTUAL TABLE ok1 USING fts5(a, tokenize='unicode61 remove_diacritics 0')",
		"CREATE VIRTUAL TABLE ok2 USING fts5(a, tokenize=ascii, prefix='2 3')",
		"CREATE VIRTUAL TABLE ok3 USING fts5(a, tokenize=porter)",
		"CREATE VIRTUAL TABLE ok4 USING fts5(a, tokenize='porter ascii')",
		"CREATE VIRTUAL TABLE ok5 USING fts5(a, tokenize='porter unicode61 remove_diacritics 0')",
		"CREATE VIRTUAL TABLE ok6 USING fts5(a, tokenize='trigram case_sensitive 1')",
		"CREATE VIRTUAL TABLE ok7 USING fts5(a, tokenize='trigram remove_diacritics 2')",
	} {
		if _, err := db.Exec(sql); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
}

func TestFTSRankColumn(t *testing.T) {
	if !oracleHasModule(t, "fts5") {
		t.Skip("oracle has no fts5 module")
	}
	setup := `CREATE VIRTUAL TABLE ft USING fts5(a, b);
INSERT INTO ft VALUES ('one','the quick brown fox'), ('two','lazy dog'), ('three','quick quick brown dogs');
`
	queries := []string{
		"SELECT rowid, printf('%.9f', rank) FROM ft WHERE ft MATCH 'quick' ORDER BY rank",
		"SELECT rowid, printf('%.9f', ft.rank) FROM ft WHERE ft MATCH 'quick OR dog' ORDER BY rowid",
		"SELECT rowid FROM ft WHERE ft MATCH 'quick' ORDER BY rank, rowid",
		"SELECT rowid, printf('%.9f', bm25(ft)) FROM ft WHERE ft MATCH 'quick' ORDER BY rowid",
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
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		if got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	// A real column named rank wins over the hidden one.
	if _, err := db.Exec("CREATE TABLE plain(rank INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO plain VALUES(7)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT rank FROM plain")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "7" {
		t.Fatalf("real rank column: %q", got)
	}
}
