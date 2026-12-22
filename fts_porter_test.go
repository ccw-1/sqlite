package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestFTSPorterStems(t *testing.T) {
	cases := map[string]string{
		"caresses": "caress", "ponies": "poni", "ties": "ti", "caress": "caress",
		"cats": "cat", "feed": "feed", "agreed": "agre", "plastered": "plaster",
		"bled": "bled", "motoring": "motor", "sing": "sing", "conflated": "conflat",
		"troubled": "troubl", "sized": "size", "hopping": "hop", "tanned": "tan",
		"falling": "fall", "hissing": "hiss", "fizzed": "fizz", "failing": "fail",
		"filing": "file", "happy": "happi", "sky": "sky", "relational": "relat",
		"conditional": "condit", "rational": "ration", "valenci": "valenc",
		"hesitanci": "hesit", "digitizer": "digit", "conformabli": "conform",
		"radicalli": "radic", "differentli": "differ", "vileli": "vile",
		"analogousli": "analog", "vietnamization": "vietnam", "predication": "predic",
		"operator": "oper", "feudalism": "feudal", "decisiveness": "decis",
		"hopefulness": "hope", "callousness": "callous", "formaliti": "formal",
		"sensitiviti": "sensit", "sensibiliti": "sensibl", "triplicate": "triplic",
		"formative": "form", "formalize": "formal", "electriciti": "electr",
		"electrical": "electr", "hopeful": "hope", "goodness": "good",
		"revival": "reviv", "allowance": "allow", "inference": "infer",
		"airliner": "airlin", "gyroscopic": "gyroscop", "adjustable": "adjust",
		"defensible": "defens", "irritant": "irrit", "replacement": "replac",
		"adjustment": "adjust", "dependent": "depend", "adoption": "adopt",
		"homologou": "homolog", "communism": "commun", "activate": "activ",
		"angulariti": "angular", "homologous": "homolog", "effective": "effect",
		"bowdlerize": "bowdler", "probate": "probat", "rate": "rate", "cease": "ceas",
		"academy": "academi", "accessory": "accessori", "acidify": "acidifi",
	}
	for word, want := range cases {
		if got := ftsStemPorter(word); got != want {
			t.Errorf("stem(%q) = %q, want %q", word, got, want)
		}
	}
}

// TestFTSPorterMatches compares stemming with the C library: every word is a
// row of its own and MATCH uses the word itself.
func TestFTSPorterMatches(t *testing.T) {
	if !oracleHasModule(t, "fts5") {
		t.Skip("oracle has no fts5 module")
	}
	words := strings.Fields(`running runs ran easily skies sky caresses ponies ties cats feed
		agreed plastered bled motoring sing conflated troubled sized hopping tanned falling
		hissing fizzed failing filing happy relational conditional rational valenci
		digitalization operator feudalism decisiveness callousness formalize electrical
		hopeful goodness revival allowance inference airliner gyroscopic adjustable
		defensible irritant replacement adjustment dependent adoption communism activate
		angularity homologous effective bowdlerize probate rate cease academy accessory`)
	var b strings.Builder
	b.WriteString("CREATE VIRTUAL TABLE p USING fts5(a, tokenize=porter);\n")
	for _, w := range words {
		fmt.Fprintf(&b, "INSERT INTO p VALUES('%s');\n", w)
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
	for _, w := range words {
		q := "SELECT rowid FROM p WHERE p MATCH '" + w + "' ORDER BY rowid"
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("word %s\ngot:\n%s\nwant:\n%s", w, got, want)
		}
	}
	// Highlight still marks the original token, not the stem.
	q := "SELECT highlight(p, 0, '[', ']') FROM p WHERE p MATCH 'run'"
	want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
		t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
	}
}
