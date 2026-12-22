package sqlite

import "strings"

// skipSQLComments returns s with leading whitespace and SQL comments removed, so a
// statement can be classified by its first word. The lexer already skips comments;
// this is for the dispatch helpers, which look at the text directly.
func skipSQLComments(s string) string {
	for {
		s = strings.TrimLeft(s, " \t\r\n")
		switch {
		case strings.HasPrefix(s, "--"):
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				s = s[i+1:]
				continue
			}
			return ""
		case strings.HasPrefix(s, "/*"):
			if i := strings.Index(s[2:], "*/"); i >= 0 {
				s = s[2+i+2:]
				continue
			}
			return ""
		}
		return s
	}
}
