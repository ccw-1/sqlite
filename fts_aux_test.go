package sqlite

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
)

// TestFTSAuxFunctions compares bm25, highlight and snippet with the C library.
// Each engine builds its own copy of the same table because the shadow storage
// is not shared.
func TestFTSAuxFunctions(t *testing.T) {
	if !oracleHasModule(t, "fts5") {
		t.Skip("oracle has no fts5 module")
	}
	setup := `CREATE VIRTUAL TABLE ft USING fts5(title, body);
INSERT INTO ft VALUES
  ('one','the quick brown fox jumps'),
  ('two','lazy dog sleeps all day'),
  ('three','quick brown dogs and a fox'),
  ('four','nothing here'),
  ('five','A quick note. Another fox appears. The end.');
`
	queries := []string{
		"SELECT rowid, printf('%.9f', bm25(ft)) FROM ft WHERE ft MATCH 'quick' ORDER BY rowid",
		"SELECT rowid, printf('%.9f', bm25(ft)) FROM ft WHERE ft MATCH 'quick OR fox' ORDER BY rowid",
		"SELECT rowid, printf('%.9f', bm25(ft)) FROM ft WHERE ft MATCH '\"quick brown\"' ORDER BY rowid",
		"SELECT rowid, printf('%.9f', bm25(ft)) FROM ft WHERE ft MATCH 'qui*' ORDER BY rowid",
		"SELECT rowid, printf('%.9f', bm25(ft, 1.0, 2.0)) FROM ft WHERE ft MATCH 'quick' ORDER BY rowid",
		"SELECT rowid, printf('%.9f', bm25(ft, 3.0, 0.5)) FROM ft WHERE ft MATCH 'quick OR fox' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 1, '[', ']') FROM ft WHERE ft MATCH 'quick NOT fox' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 1, '[', ']') FROM ft WHERE ft MATCH 'quick OR note' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 1, '<<', '>>') FROM ft WHERE ft MATCH 'brown' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 1, '[', ']') FROM ft WHERE ft MATCH 'end' ORDER BY rowid",
		"SELECT rowid, snippet(ft, 1, '[', ']', '..', 3) FROM ft WHERE ft MATCH 'fox' ORDER BY rowid",
		"SELECT rowid, snippet(ft, 1, '[', ']', '..', 1) FROM ft WHERE ft MATCH 'quick OR fox' ORDER BY rowid",
		"SELECT rowid, printf('%.9f', bm25(ft)) FROM ft WHERE ft MATCH 'end OR note' ORDER BY rowid",
		`SELECT rowid, printf('%.9f', bm25(ft)) FROM ft WHERE ft MATCH '"quick brown" OR dog' ORDER BY rowid`,
		"SELECT rowid, printf('%.9f', bm25(ft)) FROM ft WHERE ft MATCH 'quick quick' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 1, '[', ']') FROM ft WHERE ft MATCH 'quick' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 1, '[', ']') FROM ft WHERE ft MATCH 'quick OR fox' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 0, '<', '>') FROM ft WHERE ft MATCH 'quick' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 1, '', '') FROM ft WHERE ft MATCH 'brown' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 1, '*', '*') FROM ft WHERE ft MATCH 'nothing' ORDER BY rowid",
		"SELECT rowid, snippet(ft, 1, '[', ']', '..', 5) FROM ft WHERE ft MATCH 'quick OR fox' ORDER BY rowid",
		"SELECT rowid, snippet(ft, 1, '[', ']', '..', 64) FROM ft WHERE ft MATCH 'fox' ORDER BY rowid",
		"SELECT rowid, snippet(ft, -1, '[', ']', '..', 4) FROM ft WHERE ft MATCH 'another' ORDER BY rowid",
		"SELECT rowid, snippet(ft, 1, '[', ']', '...', 2) FROM ft WHERE ft MATCH 'quick' ORDER BY rowid",
		"SELECT rowid, snippet(ft, 0, '[', ']', '..', 10) FROM ft WHERE ft MATCH 'quick' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 1, '[', ']') FROM ft WHERE ft MATCH 'quick NOT fox' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 1, '[', ']') FROM ft WHERE ft MATCH 'quick OR note' ORDER BY rowid",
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

func TestFTSTokenSpans(t *testing.T) {
	text := "Hello,  big-world!"
	toks := ftsTokenSpans(text)
	if len(toks) != 3 {
		t.Fatalf("tokens: %v", toks)
	}
	for _, tok := range toks {
		if text[tok.start:tok.end] == "" {
			t.Fatalf("empty span for %q", tok.word)
		}
	}
	if toks[0].word != "hello" || text[toks[0].start:toks[0].end] != "Hello" {
		t.Fatalf("first token: %+v", toks[0])
	}
	if text[toks[1].start:toks[1].end] != "big" || text[toks[2].start:toks[2].end] != "world" {
		t.Fatalf("spans: %+v", toks)
	}
	if got := ftsTokens(text); len(got) != 3 || got[2] != "world" {
		t.Fatalf("ftsTokens: %v", got)
	}
}

// TestFTSAuxSeeded runs a fixed random corpus through bm25, highlight and
// snippet and compares with the C library.
func TestFTSAuxSeeded(t *testing.T) {
	if !oracleHasModule(t, "fts5") {
		t.Skip("oracle has no fts5 module")
	}
	words := []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta"}
	rng := rand.New(rand.NewSource(3))
	var b strings.Builder
	b.WriteString("CREATE VIRTUAL TABLE ft USING fts5(a, b);\n")
	for i := 0; i < 24; i++ {
		var cols [2][]string
		for c := 0; c < 2; c++ {
			n := rng.Intn(12)
			for j := 0; j < n; j++ {
				w := words[rng.Intn(len(words))]
				if rng.Intn(10) == 0 {
					w += "."
				}
				cols[c] = append(cols[c], w)
			}
		}
		fmt.Fprintf(&b, "INSERT INTO ft VALUES ('%s','%s');\n",
			strings.Join(cols[0], " "), strings.Join(cols[1], " "))
	}
	setup := b.String()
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
	queries := []string{
		"SELECT rowid, printf('%.9f', bm25(ft)) FROM ft WHERE ft MATCH 'alpha OR beta OR gamma' ORDER BY rowid",
		"SELECT rowid, printf('%.9f', bm25(ft, 2.0, 0.5)) FROM ft WHERE ft MATCH 'delta OR zeta' ORDER BY rowid",
		"SELECT rowid, highlight(ft, 1, '[', ']') FROM ft WHERE ft MATCH 'gamma OR eta' ORDER BY rowid",
		"SELECT rowid, snippet(ft, 1, '[', ']', '..', 4) FROM ft WHERE ft MATCH 'epsilon OR theta' ORDER BY rowid",
		"SELECT rowid, snippet(ft, -1, '[', ']', '..', 6) FROM ft WHERE ft MATCH 'alpha OR delta OR eta' ORDER BY rowid",
		"SELECT rowid, snippet(ft, 0, '[', ']', '..', 2) FROM ft WHERE ft MATCH 'beta OR theta' ORDER BY rowid",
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

func TestFTSAuxWithoutMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fts.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE VIRTUAL TABLE ft USING fts5(a)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO ft VALUES('x y'),('z')"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT bm25(ft), highlight(ft,0,'[',']'), snippet(ft,0,'[',']','..',3), highlight(ft,4,'[',']') FROM ft ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "0.0|x y|x y|\n0.0|z|z|" {
		t.Fatalf("without MATCH: %q", got)
	}
	if _, err := db.Query("SELECT snippet(ft, 4, '[', ']', '..', 3) FROM ft"); err == nil {
		t.Fatal("snippet with an out-of-range column should fail")
	}
}
