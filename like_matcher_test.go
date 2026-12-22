package sqlite

import (
	"strings"
	"testing"
)

// oldGlobMatchLikeCase is the recursive rune-based matcher the byte-oriented matcher replaced;
// it stays as the reference the new walker is compared against.
func oldGlobMatchLikeCase(s, p string, escape byte, glob bool, caseSensitive bool) bool {
	sr, pr := []rune(s), []rune(p)
	fold := !caseSensitive
	var match func(int, int) bool
	match = func(i, j int) bool {
		if j == len(pr) {
			return i == len(sr)
		}
		if escape != 0 && pr[j] == rune(escape) && j+1 < len(pr) {
			j++
			return i < len(sr) && sr[i] == pr[j] && match(i+1, j+1)
		}
		c := pr[j]
		if glob {
			switch c {
			case '*':
				return match(i, j+1) || (i < len(sr) && match(i+1, j))
			case '?':
				return i < len(sr) && match(i+1, j+1)
			case '[':
				k := j + 1
				neg := false
				if k < len(pr) && (pr[k] == '^' || pr[k] == '!') {
					neg = true
					k++
				}
				found := false
				for k < len(pr) && pr[k] != ']' {
					if k+2 < len(pr) && pr[k+1] == '-' && pr[k+2] != ']' {
						if i < len(sr) && sr[i] >= pr[k] && sr[i] <= pr[k+2] {
							found = true
						}
						k += 3
						continue
					}
					if i < len(sr) && sr[i] == pr[k] {
						found = true
					}
					k++
				}
				if k >= len(pr) {
					return i < len(sr) && sr[i] == c && match(i+1, j+1)
				}
				return i < len(sr) && found != neg && match(i+1, k+1)
			}
			return i < len(sr) && runeEqual(sr[i], c, false) && match(i+1, j+1)
		}
		switch c {
		case '%':
			return match(i, j+1) || (i < len(sr) && match(i+1, j))
		case '_':
			return i < len(sr) && match(i+1, j+1)
		}
		return i < len(sr) && runeEqual(sr[i], c, fold) && match(i+1, j+1)
	}
	return match(0, 0)
}

// The new walker must agree with the recursive reference on a wide grid of
// patterns, texts, escapes and both modes.
func TestLikeMatcherMatchesReference(t *testing.T) {
	texts := []string{
		"", "a", "ab", "abc", "abcd", "abcabc", "aXbXc", "A", "AbC", "hello",
		"hallo", "héllo", "aaa", "a%b", "a_b", "a[b", "a*b", " aa ", "ababab",
		"日本語", "a日本語b",
	}
	patterns := []string{
		"", "%", "*", "_", "?", "a", "ab", "a%", "%a", "%a%", "a%b", "a_b",
		"%a%b%", "_a", "a_", "a__", "%abc%", "ab%ab", "%a%a%", "[abc]",
		"[a-c]", "[^a]", "[!a]", "[]", "[a", "a[b", "a*b", "a?b", "\\%",
		"\\_", "a\\%b", "%%", "**", "%_%", "h_llo", "H_LLO", "日本", "a日本%",
	}
	for _, glob := range []bool{false, true} {
		for _, esc := range []byte{0, '\\'} {
			for _, cs := range []bool{false, true} {
				for _, s := range texts {
					for _, p := range patterns {
						want := oldGlobMatchLikeCase(s, p, esc, glob, cs)
						got := globMatchLikeCase(s, p, esc, glob, cs)
						if got != want {
							t.Fatalf("glob=%v escape=%q caseSensitive=%v text=%q pattern=%q: got %v want %v",
								glob, string(esc), cs, s, p, got, want)
						}
					}
				}
			}
		}
	}
}

// A pattern that made the recursive matcher exponential must finish quickly.
func TestLikeMatcherNoExponentialBacktrack(t *testing.T) {
	text := strings.Repeat("a", 400) + "b"
	if globMatchLikeCase(text, "%a%a%a%a%a%a%a%a%a%a%x", 0, false, true) {
		t.Fatal("matched a pattern the text does not contain")
	}
	if !globMatchLikeCase(text, "%a%b", 0, false, true) {
		t.Fatal("did not match a two wildcard pattern")
	}
}

func BenchmarkLikeMatch(b *testing.B) {
	text := strings.Repeat("abcdefgh", 128)
	b.Run("trailing", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = globMatchLikeCase(text, "%defgh", 0, false, true)
		}
	})
	b.Run("prefix", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = globMatchLikeCase(text, "abcdefgh%", 0, false, true)
		}
	})
	b.Run("many", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = globMatchLikeCase(text, "%ab%cd%ef%gh", 0, false, true)
		}
	})
	b.Run("reference-trailing", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = oldGlobMatchLikeCase(text, "%defgh", 0, false, true)
		}
	})
}
