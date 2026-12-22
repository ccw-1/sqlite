package sqlite

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func BenchmarkTokenizeSpans(b *testing.B) {
	word := "The quick brown fox,   jumps over the lazy dog; \t it does. "
	text := strings.Repeat(word, 40)
	tk := ftsDefaultTokenizer()
	b.Run("unicode61", func(b *testing.B) {
		b.SetBytes(int64(len(text)))
		for i := 0; i < b.N; i++ {
			_ = tk.spans(text)
		}
	})
	atk, err := ftsParseTokenizerSpec("ascii")
	if err != nil {
		b.Fatal(err)
	}
	b.Run("ascii", func(b *testing.B) {
		b.SetBytes(int64(len(text)))
		for i := 0; i < b.N; i++ {
			_ = atk.spans(text)
		}
	})
	// The rune loop the table jump replaced, as the reference.
	b.Run("reference/unicode61", func(b *testing.B) {
		b.SetBytes(int64(len(text)))
		for i := 0; i < b.N; i++ {
			_ = refSpansRunes(tk, text)
		}
	})
	b.Run("reference/ascii", func(b *testing.B) {
		b.SetBytes(int64(len(text)))
		for i := 0; i < b.N; i++ {
			_ = refSpans(atk, text)
		}
	})
}

// refSpansRunes is the rune-at-a-time unicode61 loop the table scan replaced.
func refSpansRunes(tk *ftsTokenizer, s string) []ftsTok {
	var out []ftsTok
	var b strings.Builder
	start, end := -1, -1
	flush := func() {
		if b.Len() > 0 {
			out = append(out, ftsTok{word: tk.stem(b.String()), start: start, end: end})
		}
		b.Reset()
		start, end = -1, -1
	}
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !tk.isTokenRune(r) {
			flush()
			i += size
			continue
		}
		f, keep := tk.foldRune(r)
		if keep {
			if start < 0 {
				start = i
			}
			b.WriteRune(f)
			end = i + size
		}
		i += size
	}
	flush()
	return out
}

// refSpans is the per-character tokenizer loop the table scan replaced.
func refSpans(tk *ftsTokenizer, s string) []ftsTok {
	var out []ftsTok
	var b strings.Builder
	start, end := -1, -1
	flush := func() {
		if b.Len() > 0 {
			out = append(out, ftsTok{word: tk.stem(b.String()), start: start, end: end})
		}
		b.Reset()
		start, end = -1, -1
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		r := rune(c)
		var ok bool
		if c >= 0x80 {
			ok = tk.separators == nil || !tk.separators[r]
		} else {
			ok = tk.isTokenRune(r)
		}
		if !ok {
			flush()
			continue
		}
		if start < 0 {
			start = i
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
		end = i + 1
	}
	flush()
	return out
}
