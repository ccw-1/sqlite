package sqlite

import (
	"fmt"
	"strings"
)

type cteDef struct {
	name            string
	columns         []string
	query           string
	materialized    bool
	notMaterialized bool
}

func parseWith(sql string) (defs []cteDef, recursive bool, body string, err error) {
	s := strings.TrimSpace(sql)
	if !hasWordAt(s, 0, "WITH") {
		return nil, false, "", fmt.Errorf("%w: expected WITH", ErrSyntax)
	}
	i := skipSpace(s, 4)
	if hasWordAt(s, i, "RECURSIVE") {
		recursive = true
		i = skipSpace(s, i+9)
	}
	for {
		name, next, e := scanName(s, i)
		if e != nil {
			return nil, false, "", e
		}
		i = skipSpace(s, next)
		var columns []string
		if i < len(s) && s[i] == '(' {
			body, next, e := scanParen(s, i)
			if e != nil {
				return nil, false, "", e
			}
			for _, part := range splitTopLevel(body) {
				n, _, e := scanName(strings.TrimSpace(part), 0)
				if e != nil {
					return nil, false, "", e
				}
				columns = append(columns, n)
			}
			i = skipSpace(s, next)
		}
		if !hasWordAt(s, i, "AS") {
			return nil, false, "", fmt.Errorf("%w: expected AS", ErrSyntax)
		}
		i = skipSpace(s, i+2)
		materialized := false
		notMaterialized := false
		if hasWordAt(s, i, "NOT") {
			i = skipSpace(s, i+3)
			if !hasWordAt(s, i, "MATERIALIZED") {
				return nil, false, "", fmt.Errorf("%w: expected MATERIALIZED after NOT", ErrSyntax)
			}
			notMaterialized = true
			i = skipSpace(s, i+12)
		} else if hasWordAt(s, i, "MATERIALIZED") {
			materialized = true
			i = skipSpace(s, i+12)
		}
		if i >= len(s) || s[i] != '(' {
			return nil, false, "", fmt.Errorf("%w: expected ( in WITH", ErrSyntax)
		}
		end, ok := matchingParen(s, i)
		if !ok {
			return nil, false, "", fmt.Errorf("%w: unterminated CTE", ErrSyntax)
		}
		defs = append(defs, cteDef{name: name, columns: columns, query: strings.TrimSpace(s[i+1 : end]), materialized: materialized, notMaterialized: notMaterialized})
		i = skipSpace(s, end+1)
		if i < len(s) && s[i] == ',' {
			i = skipSpace(s, i+1)
			continue
		}
		break
	}
	if i >= len(s) {
		return nil, false, "", fmt.Errorf("%w: WITH needs a body", ErrSyntax)
	}
	return defs, recursive, strings.TrimSpace(s[i:]), nil
}

func (db *DB) expandCTE(sql string) (string, error) {
	return expandCTEWith(func(q string) (*Rows, error) { return db.query(q) }, sql)
}

func (t *Tx) expandCTE(sql string) (string, error) {
	return expandCTEWith(func(q string) (*Rows, error) { return t.Query(q) }, sql)
}

func expandCTEWith(run func(string) (*Rows, error), sql string) (string, error) {
	defs, _, body, err := parseWith(sql)
	if err != nil {
		return "", err
	}
	expanded := make([]cteDef, 0, len(defs))
	for _, d := range defs {
		q := d.query
		for _, prev := range expanded {
			q = rewriteCTETable(q, prev)
		}
		if hasCTETable(q, d.name) {
			q, err = recursiveCTE(run, d, q, expanded)
			if err != nil {
				return "", err
			}
		} else if len(d.columns) > 0 || d.materialized {
			r, err := run(q)
			if err != nil {
				return "", err
			}
			names := append([]string(nil), r.Columns()...)
			var rows [][]Value
			for r.Next() {
				rows = append(rows, append([]Value(nil), r.Values()...))
			}
			if err := r.Err(); err != nil {
				r.Close()
				return "", err
			}
			if len(d.columns) > 0 {
				if len(names) != len(d.columns) {
					r.Close()
					return "", fmt.Errorf("%w: CTE column count", ErrConstraint)
				}
				names = d.columns
			}
			r.Close()
			q = materializeCTE(names, rows, false)
		}
		expanded = append(expanded, cteDef{name: d.name, columns: d.columns, query: q})
	}
	for _, d := range expanded {
		body = rewriteCTETable(body, d)
	}
	return body, nil
}

func hasCTETable(sql, name string) bool {
	var b strings.Builder
	// Reuse the rewriter with an obviously different replacement and compare.
	_ = b
	dummy := cteDef{name: name, query: "__cte_probe__"}
	return rewriteCTETable(sql, dummy) != sql
}

func recursiveCTE(run func(string) (*Rows, error), def cteDef, query string, prev []cteDef) (string, error) {
	parts, all, ok := splitTopLevelUnion(query)
	if !ok || len(parts) < 2 {
		return "", fmt.Errorf("%w: recursive CTE needs a UNION", ErrUnsupported)
	}
	seed := parts[0]
	for _, p := range prev {
		seed = rewriteCTETable(seed, p)
	}
	r, err := run(seed)
	if err != nil {
		return "", err
	}
	columns := append([]string(nil), def.columns...)
	if len(columns) == 0 {
		columns = append([]string(nil), r.Columns()...)
	}
	if len(columns) != len(r.Columns()) {
		r.Close()
		return "", fmt.Errorf("%w: CTE column count", ErrConstraint)
	}
	var allRows [][]Value
	seen := make(map[string]bool)
	var current [][]Value
	for r.Next() {
		row := append([]Value(nil), r.Values()...)
		key := string(encodeRecord(row))
		if !seen[key] {
			seen[key] = true
			allRows = append(allRows, row)
			current = append(current, row)
		}
	}
	r.Close()
	for iteration := 0; iteration < 10000 && len(current) > 0; iteration++ {
		var next [][]Value
		for i := 1; i < len(parts); i++ {
			arm := parts[i]
			mat := materializeCTE(columns, current, false)
			arm = rewriteCTETable(arm, cteDef{name: def.name, query: mat})
			for _, p := range prev {
				arm = rewriteCTETable(arm, p)
			}
			rr, err := run(arm)
			if err != nil {
				return "", err
			}
			for rr.Next() {
				row := append([]Value(nil), rr.Values()...)
				key := string(encodeRecord(row))
				if all[i-1] {
					allRows = append(allRows, row)
					next = append(next, row)
				} else if !seen[key] {
					seen[key] = true
					allRows = append(allRows, row)
					next = append(next, row)
				}
			}
			err = rr.Err()
			rr.Close()
			if err != nil {
				return "", err
			}
		}
		current = next
	}
	return materializeCTE(columns, allRows, false), nil
}

func materializeCTE(columns []string, rows [][]Value, empty bool) string {
	if len(rows) == 0 {
		var b strings.Builder
		b.WriteString("SELECT ")
		for i, c := range columns {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString("NULL AS ")
			b.WriteString(quoteIdent(c))
		}
		b.WriteString(" WHERE 0")
		return b.String()
	}
	var b strings.Builder
	for ri, row := range rows {
		if ri > 0 {
			b.WriteString(" UNION ALL ")
		}
		b.WriteString("SELECT ")
		for i := range columns {
			if i > 0 {
				b.WriteString(", ")
			}
			v := Null()
			if i < len(row) {
				v = row[i]
			}
			b.WriteString(quoteValue(v))
			b.WriteString(" AS ")
			b.WriteString(quoteIdent(columns[i]))
		}
	}
	return b.String()
}

func rewriteCTETable(sql string, def cteDef) string {
	replacement := "(" + def.query + ")"
	name := def.name
	var b strings.Builder
	i := 0
	prev := ""
	for i < len(sql) {
		c := sql[i]
		if c == '\'' || c == '"' || c == '`' || c == '[' {
			q := c
			close := q
			if q == '[' {
				close = ']'
			}
			j := i + 1
			for j < len(sql) {
				if sql[j] == close {
					if q != '[' && j+1 < len(sql) && sql[j+1] == close {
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
			prev = ""
			continue
		}
		if c == '-' && i+1 < len(sql) && sql[i+1] == '-' {
			j := i
			for j < len(sql) && sql[j] != '\n' {
				j++
			}
			b.WriteString(sql[i:j])
			i = j
			prev = ""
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
			prev = ""
			continue
		}
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80 {
			j := i + 1
			for j < len(sql) && (sql[j] == '_' || sql[j] >= '0' && sql[j] <= '9' || sql[j] >= 'A' && sql[j] <= 'Z' || sql[j] >= 'a' && sql[j] <= 'z' || sql[j] >= 0x80) {
				j++
			}
			word := sql[i:j]
			replace := strings.EqualFold(word, name) && (strings.EqualFold(prev, "FROM") || strings.EqualFold(prev, "JOIN") || prev == ",")
			if replace {
				b.WriteString(replacement)
				next := skipSpace(sql, j)
				if !hasWordAt(sql, next, "AS") {
					b.WriteString(" AS ")
					b.WriteString(quoteIdent(name))
				}
			} else {
				b.WriteString(word)
			}
			prev = word
			i = j
			continue
		}
		if c == ',' {
			prev = ","
		} else if c == '(' || c == ')' || c == '.' {
			prev = ""
		} else if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
		} else {
			prev = ""
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}
