package sqlite

import (
	"encoding/hex"
	"fmt"
	"strings"
)

type corrSub struct {
	kind        string
	sql         string
	placeholder string
}

// expandSubqueries replaces non-correlated subqueries with literals before the
// outer statement is parsed. Scalar subqueries become one literal, IN
// subqueries become a value list, and EXISTS subqueries become 1 or 0. When
// allowCorr is true, a subquery that fails without an outer row becomes a
// placeholder column and is recorded in corr.
func expandSubqueries(sql string, exec func(string) (*Rows, error), allowCorr bool, corr *[]corrSub) (string, error) {
	var b strings.Builder
	for i := 0; i < len(sql); {
		c := sql[i]
		if c == '\'' || c == '"' || c == '`' {
			q := c
			j := i + 1
			for j < len(sql) {
				if sql[j] == q {
					if j+1 < len(sql) && sql[j+1] == q {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '[' {
			j := i + 1
			for j < len(sql) && sql[j] != ']' {
				j++
			}
			if j < len(sql) {
				j++
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '-' && i+1 < len(sql) && sql[i+1] == '-' {
			j := i
			for j < len(sql) && sql[j] != '\n' {
				j++
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '/' && i+1 < len(sql) && sql[i+1] == '*' {
			j := i + 2
			for j+1 < len(sql) && !(sql[j] == '*' && sql[j+1] == '/') {
				j++
			}
			if j+1 < len(sql) {
				j += 2
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80 {
			j := i
			for j < len(sql) && (sql[j] == '_' || sql[j] == '$' || sql[j] >= '0' && sql[j] <= '9' || sql[j] >= 'A' && sql[j] <= 'Z' || sql[j] >= 'a' && sql[j] <= 'z' || sql[j] >= 0x80) {
				j++
			}
			word := sql[i:j]
			if strings.EqualFold(word, "EXISTS") {
				k := skipSpace(sql, j)
				if k < len(sql) && sql[k] == '(' {
					end, ok := matchingParen(sql, k)
					if ok && startsWithSelect(sql[k+1:end]) {
						rows, err := exec(sql[k+1 : end])
						if err != nil {
							if !allowCorr {
								return "", err
							}
							ph := fmt.Sprintf("__corr_%d__", len(*corr))
							*corr = append(*corr, corrSub{kind: "exists", sql: sql[k+1 : end], placeholder: ph})
							b.WriteString(ph)
							i = end + 1
							continue
						}
						n := 0
						for rows.Next() {
							n++
							break
						}
						rows.Close()
						if n > 0 {
							b.WriteString("1")
						} else {
							b.WriteString("0")
						}
						i = end + 1
						continue
					}
				}
			}
			b.WriteString(word)
			i = j
			continue
		}
		if c == '(' {
			end, ok := matchingParen(sql, i)
			if ok && startsWithWith(sql[i+1:end]) {
				// A parenthesised statement with its own WITH clause (a derived
				// table, or the body of one) is executed as a statement of its own,
				// so its subqueries are expanded when that statement runs. Walking
				// into it would inline a CTE body here: `(WITH c AS (SELECT ...))`
				// used to reach the parser with the CTE body replaced by 1.
				b.WriteString(sql[i : end+1])
				i = end + 1
				continue
			}
			if ok && startsWithSelect(sql[i+1:end]) {
				// The parenthesised body of a CTE, `WITH name AS (SELECT ...)`, is not a
				// scalar subquery: expanding it would leave `WITH name AS 1`, which does
				// not parse.
				if prev := previousWord(b.String()); strings.EqualFold(prev, "AS") {
					b.WriteString(sql[i : end+1])
					i = end + 1
					continue
				}
				prev := previousWord(b.String())
				if strings.EqualFold(prev, "FROM") || strings.EqualFold(prev, "JOIN") {
					b.WriteString(sql[i : end+1])
					i = end + 1
					continue
				}
				rows, err := exec(sql[i+1 : end])
				if err != nil {
					if !allowCorr {
						return "", err
					}
					kind := "scalar"
					ph := fmt.Sprintf("__corr_%d__", len(*corr))
					if strings.EqualFold(prev, "IN") {
						kind = "in"
						ph = fmt.Sprintf("__corrin_%d__", len(*corr))
					}
					*corr = append(*corr, corrSub{kind: kind, sql: sql[i+1 : end], placeholder: ph})
					if kind == "in" {
						b.WriteString("(" + ph + ")")
					} else {
						b.WriteString(ph)
					}
					i = end + 1
					continue
				}
				if strings.EqualFold(prev, "IN") {
					lit, err := inListLiteral(rows, rowValueBefore(sql, i))
					if err != nil {
						return "", err
					}
					b.WriteString(lit)
				} else {
					lit, err := scalarLiteral(rows)
					if err != nil {
						return "", err
					}
					b.WriteString(lit)
				}
				rows.Close()
				i = end + 1
				continue
			}
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), nil
}

func startsWithSelect(s string) bool {
	i := skipSpace(s, 0)
	return hasWordAt(s, i, "SELECT")
}

func startsWithWith(s string) bool {
	i := skipSpace(s, 0)
	return hasWordAt(s, i, "WITH")
}

func matchingParen(s string, open int) (int, bool) {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '\'', '"', '`':
			q := s[i]
			i++
			for i < len(s) {
				if s[i] == q {
					if i+1 < len(s) && s[i+1] == q {
						i += 2
						continue
					}
					break
				}
				i++
			}
		case '[':
			for i < len(s) && s[i] != ']' {
				i++
			}
		case '-':
			if i+1 < len(s) && s[i+1] == '-' {
				for i < len(s) && s[i] != '\n' {
					i++
				}
			}
		case '/':
			if i+1 < len(s) && s[i+1] == '*' {
				i += 2
				for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
					i++
				}
				i++
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return 0, false
}

func previousWord(s string) string {
	i := len(s) - 1
	for i >= 0 && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i--
	}
	end := i + 1
	for i >= 0 && (s[i] == '_' || s[i] >= '0' && s[i] <= '9' || s[i] >= 'A' && s[i] <= 'Z' || s[i] >= 'a' && s[i] <= 'z' || s[i] >= 0x80) {
		i--
	}
	return s[i+1 : end]
}

func scalarLiteral(rows *Rows) (string, error) {
	if !rows.Next() {
		return "NULL", nil
	}
	if len(rows.Values()) != 1 {
		return "", fmt.Errorf("%w: scalar subquery must return one column", ErrSyntax)
	}
	return triggerLiteral(rows.Values()[0]), nil
}

func inListLiteral(rows *Rows, asRow bool) (string, error) {
	var b strings.Builder
	b.WriteByte('(')
	first := true
	for rows.Next() {
		vals := rows.Values()
		if asRow {
			// A row value on the left compares each result row as a tuple.
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString("X'")
			b.WriteString(hex.EncodeToString(encodeRecord(vals)))
			b.WriteByte('\'')
			continue
		}
		if len(vals) != 1 {
			return "", fmt.Errorf("%w: IN subquery must return one column", ErrSyntax)
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(triggerLiteral(vals[0]))
	}
	b.WriteByte(')')
	return b.String(), nil
}

// rowValueBefore reports whether the operand before an IN subquery, whose
// opening parenthesis is at pos, is a row value instead of a single
// expression. The text is scanned backwards because the expansion runs before
// the parser sees the statement.
func rowValueBefore(sql string, pos int) bool {
	i := pos - 1
	for i >= 0 && isSpaceByte(sql[i]) {
		i--
	}
	// Skip the IN keyword, and NOT when it precedes it.
	end := i + 1
	for i >= 0 && isWordByte(sql[i]) {
		i--
	}
	if !strings.EqualFold(sql[i+1:end], "IN") {
		return false
	}
	for i >= 0 && isSpaceByte(sql[i]) {
		i--
	}
	end = i + 1
	for i >= 0 && isWordByte(sql[i]) {
		i--
	}
	if strings.EqualFold(sql[i+1:end], "NOT") {
		for i >= 0 && isSpaceByte(sql[i]) {
			i--
		}
	} else {
		i = end - 1
	}
	if i < 0 || sql[i] != ')' {
		return false
	}
	// Find the matching '(' and look for a top level comma inside it.
	depth := 0
	open := -1
	for j := i; j >= 0; j-- {
		switch sql[j] {
		case ')':
			depth++
		case '(':
			depth--
			if depth == 0 {
				open = j
			}
		}
		if open >= 0 {
			break
		}
	}
	if open < 0 {
		return false
	}
	depth = 0
	for j := open + 1; j < i; j++ {
		switch sql[j] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}
