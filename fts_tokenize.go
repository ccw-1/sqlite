package sqlite

import (
	"fmt"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// ftsMode names the token scanning rule of a full text tokenizer.
type ftsMode int

const (
	ftsModeUnicode ftsMode = iota
	ftsModeASCII
	ftsModeTrigram
)

// ftsTokenizer describes how a full text table splits and folds text. The
// default is the unicode61 tokenizer with diacritic removal, matching fts5.
type ftsTokenizer struct {
	mode             ftsMode
	removeDiacritics int
	caseSensitive    bool
	porter           bool
	extra            map[rune]bool
	separators       map[rune]bool
	// tokenByte marks the bytes that can start a token, so a scan skips a run
	// of separators with one TRT per 256 bytes instead of per character.
	tokenByte [256]byte
	once      sync.Once
}

func ftsDefaultTokenizer() *ftsTokenizer {
	return &ftsTokenizer{mode: ftsModeUnicode, removeDiacritics: 1}
}

// tokenBytes returns the byte table that marks token-starting bytes, building it
// once. A byte at or above 0x80 is marked as a token byte because it can only
// be part of a multi-byte character, which the rune loop decides.
func (tk *ftsTokenizer) tokenBytes() *[256]byte {
	tk.once.Do(func() {
		for c := 0; c < 256; c++ {
			r := rune(c)
			if c >= 0x80 {
				tk.tokenByte[c] = 1
				continue
			}
			if tk.isTokenRune(r) {
				tk.tokenByte[c] = 1
			}
		}
	})
	return &tk.tokenByte
}

// ftsTokenizerFor returns the tokenizer of a full text table. fts3 and fts4
// use a simple lower case tokenizer without diacritic removal.
func ftsTokenizerFor(tab *Table) *ftsTokenizer {
	if tab == nil || tab.Module != "fts5" {
		return &ftsTokenizer{mode: ftsModeUnicode}
	}
	tk, err := ftsParseTokenizerArgs(tab.ModuleArgs)
	if err != nil || tk == nil {
		return ftsDefaultTokenizer()
	}
	return tk
}

// ftsParseTokenizerArgs reads the tokenize= option of an fts5 module argument
// list. Without the option the default unicode61 tokenizer applies.
func ftsParseTokenizerArgs(args string) (*ftsTokenizer, error) {
	for _, part := range splitTopLevel(args) {
		part = strings.TrimSpace(part)
		eq := findTopLevelByte(part, '=')
		if eq < 0 {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(part[:eq]))
		if name != "tokenize" {
			continue
		}
		value := strings.TrimSpace(part[eq+1:])
		return ftsParseTokenizerSpec(value)
	}
	return ftsDefaultTokenizer(), nil
}

// ftsParseTokenizerSpec parses the value of tokenize=, for example
// 'unicode61 remove_diacritics 2', ascii, trigram or porter.
func ftsParseTokenizerSpec(value string) (*ftsTokenizer, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, fmt.Errorf("%w: empty tokenize option", ErrSyntax)
	}
	if value[0] == '\'' || value[0] == '"' {
		q := value[0]
		if len(value) < 2 || value[len(value)-1] != q {
			return nil, fmt.Errorf("%w: unterminated tokenize option", ErrSyntax)
		}
		value = value[1 : len(value)-1]
	}
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return nil, fmt.Errorf("%w: empty tokenize option", ErrSyntax)
	}
	tk := ftsDefaultTokenizer()
	i := 0
	if strings.ToLower(fields[0]) == "porter" {
		tk.porter = true
		i = 1
		if i == len(fields) {
			return tk, nil
		}
	}
	switch strings.ToLower(fields[i]) {
	case "unicode61":
		tk.mode = ftsModeUnicode
	case "ascii":
		tk.mode = ftsModeASCII
		tk.removeDiacritics = 0
	case "trigram":
		tk.mode = ftsModeTrigram
		tk.removeDiacritics = 0
	case "porter":
		return nil, fmt.Errorf("%w: nested porter tokenizer", ErrSyntax)
	default:
		return nil, fmt.Errorf("%w: tokenizer %s", ErrSyntax, fields[i])
	}
	i++
	for ; i < len(fields); i++ {
		opt := strings.ToLower(fields[i])
		next := func() (string, error) {
			if i+1 >= len(fields) {
				return "", fmt.Errorf("%w: %s needs a value", ErrSyntax, opt)
			}
			i++
			return fields[i], nil
		}
		switch opt {
		case "remove_diacritics":
			v, err := next()
			if err != nil {
				return nil, err
			}
			switch v {
			case "0":
				tk.removeDiacritics = 0
			case "1":
				tk.removeDiacritics = 1
			case "2":
				tk.removeDiacritics = 2
			default:
				return nil, fmt.Errorf("%w: remove_diacritics %s", ErrSyntax, v)
			}
		case "case_sensitive":
			v, err := next()
			if err != nil {
				return nil, err
			}
			if tk.mode != ftsModeTrigram {
				return nil, fmt.Errorf("%w: case_sensitive needs trigram", ErrSyntax)
			}
			switch v {
			case "0":
				tk.caseSensitive = false
			case "1":
				tk.caseSensitive = true
			default:
				return nil, fmt.Errorf("%w: case_sensitive %s", ErrSyntax, v)
			}
		case "tokenchars", "separators":
			if tk.mode == ftsModeTrigram {
				return nil, fmt.Errorf("%w: %s needs unicode61 or ascii", ErrSyntax, opt)
			}
			v, err := next()
			if err != nil {
				return nil, err
			}
			set := tk.extra
			if opt == "separators" {
				set = tk.separators
			}
			if set == nil {
				set = map[rune]bool{}
			}
			for _, r := range v {
				set[r] = true
			}
			if opt == "separators" {
				tk.separators = set
			} else {
				tk.extra = set
			}
		default:
			return nil, fmt.Errorf("%w: tokenizer option %s", ErrSyntax, fields[i])
		}
	}
	if tk.mode == ftsModeTrigram && tk.caseSensitive && tk.removeDiacritics != 0 {
		return nil, fmt.Errorf("%w: trigram needs case folding for remove_diacritics", ErrSyntax)
	}
	if tk.mode == ftsModeASCII {
		tk.removeDiacritics = 0
	}
	return tk, nil
}

// ftsValidateTokenizer reports an invalid tokenize option when a table is
// created, so a bad tokenizer is rejected up front.
func ftsValidateTokenizer(module string, args string) error {
	if module != "fts5" {
		return nil
	}
	if _, err := ftsParseTokenizerArgs(args); err != nil {
		return err
	}
	return nil
}

func (tk *ftsTokenizer) isTokenRune(r rune) bool {
	if tk.separators != nil && tk.separators[r] {
		return false
	}
	if tk.extra != nil && tk.extra[r] {
		return true
	}
	if tk.mode == ftsModeASCII {
		if r >= 0x80 {
			return true
		}
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
	}
	if ftsIsDiacritic(r) {
		return true
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func (tk *ftsTokenizer) foldRune(r rune) (rune, bool) {
	if tk.mode == ftsModeASCII {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		return r, true
	}
	if tk.removeDiacritics > 0 && ftsIsDiacritic(r) {
		return 0, false
	}
	if !tk.caseSensitive {
		r = ftsFoldCase(r)
	}
	if tk.removeDiacritics > 0 {
		if base := ftsRemoveDiacritic(r, tk.removeDiacritics == 2); base != r {
			return base, true
		}
	}
	return r, true
}

// spans tokenizes text with byte offsets.
func (tk *ftsTokenizer) spans(s string) []ftsTok {
	switch tk.mode {
	case ftsModeTrigram:
		return tk.trigramSpans(s)
	case ftsModeASCII:
		return tk.asciiSpans(s)
	}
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
	tbl := tk.tokenBytes()
	for i := 0; i < len(s); {
		if c := s[i]; c < 0x80 {
			// ASCII is answered by the byte table and a byte fold, without the
			// unicode tables foldRune and isTokenRune consult.
			if tbl[c] == 0 {
				flush()
				i++
				continue
			}
			if !tk.caseSensitive && c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if start < 0 {
				start = i
			}
			b.WriteByte(c)
			end = i + 1
			i++
			continue
		}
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

func (tk *ftsTokenizer) asciiSpans(s string) []ftsTok {
	var out []ftsTok
	var b strings.Builder
	start := -1
	flush := func(end int) {
		if b.Len() > 0 {
			out = append(out, ftsTok{word: tk.stem(b.String()), start: start, end: end})
		}
		b.Reset()
		start = -1
	}
	tbl := tk.tokenBytes()
	for i := 0; i < len(s); i++ {
		c := s[i]
		var ok bool
		if c < 0x80 {
			// The byte table answers the ASCII case without a map lookup.
			ok = tbl[c] != 0
		} else {
			ok = tk.separators == nil || !tk.separators[rune(c)]
		}
		if !ok {
			flush(i)
			continue
		}
		if start < 0 {
			start = i
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	flush(len(s))
	return out
}

// trigramSpans emits a token for every window of three folded characters,
// including spaces.
func (tk *ftsTokenizer) trigramSpans(s string) []ftsTok {
	type ch struct {
		r          rune
		start, end int
	}
	var chars []ch
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		f, keep := tk.foldRune(r)
		if keep {
			chars = append(chars, ch{r: f, start: i, end: i + size})
		}
		i += size
	}
	if len(chars) < 3 {
		return nil
	}
	out := make([]ftsTok, 0, len(chars)-2)
	var b strings.Builder
	for i := 0; i+2 < len(chars); i++ {
		b.Reset()
		b.WriteRune(chars[i].r)
		b.WriteRune(chars[i+1].r)
		b.WriteRune(chars[i+2].r)
		out = append(out, ftsTok{word: b.String(), start: chars[i].start, end: chars[i+2].end})
	}
	return out
}

func (tk *ftsTokenizer) stem(word string) string {
	if tk.porter {
		return ftsStemPorter(word)
	}
	return word
}

func (tk *ftsTokenizer) words(s string) []string {
	toks := tk.spans(s)
	if len(toks) == 0 {
		return nil
	}
	out := make([]string, len(toks))
	for i, t := range toks {
		out[i] = t.word
	}
	return out
}
