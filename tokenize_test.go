package sqlite

import (
	"strings"
	"testing"
)

// The byte-table tokenizer must produce exactly what the rune-at-a-time loop
// produces, including for high bytes and configured separators.
func TestTokenizerTableMatchesRunes(t *testing.T) {
	texts := []string{
		"", "a", "The quick brown fox", "  leading and trailing  ",
		"tab\tnewline\ncomma, semicolon; quote'\"", "café naïve", "日本語 text",
		"a1b2c3", "UPPER lower MiXeD", "x_y-z", "…dash—and—em",
		strings.Repeat("word, ", 50),
	}
	specs := []string{"unicode61", "unicode61 remove_diacritics 0", "unicode61 remove_diacritics 2",
		"unicode61 separators '+'", "unicode61 tokenchars '-'", "ascii", "ascii tokenchars '_'"}
	for _, spec := range specs {
		tk, err := ftsParseTokenizerSpec(spec)
		if err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
		for _, text := range texts {
			got := tk.spans(text)
			want := refSpansRunes(tk, text)
			if len(got) != len(want) {
				t.Fatalf("%s %q: %d tokens, want %d (%v vs %v)", spec, text, len(got), len(want), got, want)
			}
			for i := range got {
				if got[i] != want[i] {
					t.Fatalf("%s %q token %d: %+v, want %+v", spec, text, i, got[i], want[i])
				}
			}
		}
	}
}
