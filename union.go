package sqlite

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

type compoundOp int

const (
	compoundUnion compoundOp = iota
	compoundUnionAll
	compoundIntersect
	compoundExcept
)

// splitTopLevelCompound splits a SELECT compound at UNION, INTERSECT and
// EXCEPT outside parentheses, strings and quoted names.
func splitTopLevelCompound(sql string) (parts []string, ops []compoundOp, ok bool) {
	s := strings.TrimSpace(sql)
	if !hasWordAt(s, 0, "SELECT") && !hasWordAt(s, 0, "VALUES") {
		return nil, nil, false
	}
	depth := 0
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c == '\'' || c == '"' || c == '`' || c == '[' {
			q := c
			close := q
			if q == '[' {
				close = ']'
			}
			i++
			for i < len(s) {
				if s[i] == close {
					if q != '[' && i+1 < len(s) && s[i+1] == close {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		if c == '(' {
			depth++
			i++
			continue
		}
		if c == ')' {
			if depth > 0 {
				depth--
			}
			i++
			continue
		}
		if depth == 0 && hasWordAt(s, i, "UNION") {
			parts = append(parts, strings.TrimSpace(s[start:i]))
			i = skipSpace(s, i+5)
			op := compoundUnion
			if hasWordAt(s, i, "ALL") {
				op = compoundUnionAll
				i = skipSpace(s, i+3)
			}
			ops = append(ops, op)
			start = i
			continue
		}
		if depth == 0 && hasWordAt(s, i, "INTERSECT") {
			parts = append(parts, strings.TrimSpace(s[start:i]))
			ops = append(ops, compoundIntersect)
			i = skipSpace(s, i+9)
			start = i
			continue
		}
		if depth == 0 && hasWordAt(s, i, "EXCEPT") {
			parts = append(parts, strings.TrimSpace(s[start:i]))
			ops = append(ops, compoundExcept)
			i = skipSpace(s, i+6)
			start = i
			continue
		}
		i++
	}
	if len(parts) == 0 || len(ops) == 0 {
		return nil, nil, false
	}
	parts = append(parts, strings.TrimSpace(s[start:]))
	return parts, ops, true
}

// splitTopLevelUnion keeps the UNION-only view used by CTE expansion.
func splitTopLevelUnion(sql string) (parts []string, all []bool, ok bool) {
	parts, ops, ok := splitTopLevelCompound(sql)
	if !ok || len(ops) == 0 {
		return nil, nil, false
	}
	for _, op := range ops {
		if op != compoundUnion && op != compoundUnionAll {
			return nil, nil, false
		}
		all = append(all, op == compoundUnionAll)
	}
	return parts, all, true
}

func (db *DB) queryCompound(sql string) (*Rows, error) {
	return queryCompoundRows(func(q string) (*Rows, error) { return db.query(q) }, sql)
}

func (db *DB) queryUnion(sql string) (*Rows, error) { return db.queryCompound(sql) }

func queryUnionRows(run func(string) (*Rows, error), sql string) (*Rows, error) {
	return queryCompoundRows(run, sql)
}

func queryCompoundRows(run func(string) (*Rows, error), sql string) (*Rows, error) {
	body, orderPart, limitPart := splitCompoundTail(sql)
	parts, ops, ok := splitTopLevelCompound(body)
	if !ok || len(ops) == 0 {
		return nil, fmt.Errorf("%w: not a compound SELECT", ErrSyntax)
	}
	var cols []string
	var data [][]Value
	seen := make(map[string]bool)
	for i, part := range parts {
		r, err := run(strings.TrimSuffix(strings.TrimSpace(part), ";"))
		if err != nil {
			return nil, err
		}
		if i == 0 {
			cols = append([]string(nil), r.Columns()...)
		} else if len(r.Columns()) != len(cols) {
			r.Close()
			return nil, fmt.Errorf("%w: compound SELECT arms have different column counts", ErrConstraint)
		}
		var rows [][]Value
		right := make(map[string]bool)
		for r.Next() {
			row := append([]Value(nil), r.Values()...)
			rows = append(rows, row)
			if i > 0 {
				right[string(encodeRecord(row))] = true
			}
		}
		err = r.Err()
		r.Close()
		if err != nil {
			return nil, err
		}
		if i == 0 {
			switch ops[0] {
			case compoundUnion, compoundIntersect, compoundExcept:
				data = dedupeCompoundRows(rows)
			default:
				data = rows
			}
			for _, row := range data {
				seen[string(encodeRecord(row))] = true
			}
			continue
		}
		switch ops[i-1] {
		case compoundUnionAll:
			data = append(data, rows...)
			for _, row := range rows {
				seen[string(encodeRecord(row))] = true
			}
		case compoundUnion:
			for _, row := range rows {
				key := string(encodeRecord(row))
				if seen[key] {
					continue
				}
				seen[key] = true
				data = append(data, row)
			}
		case compoundIntersect:
			next := make([][]Value, 0, len(data))
			kept := make(map[string]bool)
			for _, row := range data {
				key := string(encodeRecord(row))
				if right[key] && !kept[key] {
					kept[key] = true
					next = append(next, row)
				}
			}
			data = next
			seen = kept
		case compoundExcept:
			next := make([][]Value, 0, len(data))
			kept := make(map[string]bool)
			for _, row := range data {
				key := string(encodeRecord(row))
				if !right[key] && !kept[key] {
					kept[key] = true
					next = append(next, row)
				}
			}
			data = next
			seen = kept
		}
	}
	data, err := applyCompoundTail(data, cols, orderPart, limitPart)
	if err != nil {
		return nil, err
	}
	return &Rows{cols: cols, data: data}, nil
}

func splitCompoundTail(sql string) (body, orderPart, limitPart string) {
	body = sql
	orderPos := findTopLevelKeyword(body, "ORDER")
	if orderPos >= 0 {
		p := skipSpace(body, orderPos+5)
		if hasWordAt(body, p, "BY") {
			p = skipSpace(body, p+2)
			orderPart = body[p:]
			body = body[:orderPos]
		}
	}
	limitPos := findTopLevelKeyword(body, "LIMIT")
	if limitPos >= 0 {
		limitPart = body[limitPos+5:]
		body = body[:limitPos]
	}
	if orderPart != "" {
		if p := findTopLevelKeyword(orderPart, "LIMIT"); p >= 0 {
			limitPart = orderPart[p+5:]
			orderPart = orderPart[:p]
		}
	}
	return strings.TrimSpace(body), strings.TrimSpace(orderPart), strings.TrimSpace(limitPart)
}

type compoundOrder struct {
	col        int
	expr       qexpr
	desc       bool
	nullsSet   bool
	nullsFirst bool
}

func applyCompoundTail(data [][]Value, cols []string, orderPart, limitPart string) ([][]Value, error) {
	if orderPart != "" {
		orders, err := parseCompoundOrder(orderPart, cols)
		if err != nil {
			return nil, err
		}
		sort.SliceStable(data, func(i, j int) bool {
			for _, o := range orders {
				var a, b Value
				if o.expr != nil {
					a, _ = o.expr.eval(0, data[i])
					b, _ = o.expr.eval(0, data[j])
				} else {
					if o.col >= len(data[i]) || o.col >= len(data[j]) {
						continue
					}
					a, b = data[i][o.col], data[j][o.col]
				}
				c := compareOrderTerm(orderTerm{desc: o.desc, nullsSet: o.nullsSet, nullsFirst: o.nullsFirst}, a, b)
				if c != 0 {
					return c < 0
				}
			}
			return false
		})
	}
	if limitPart != "" {
		limit, offset, err := parseLimit(limitPart)
		if err != nil {
			return nil, err
		}
		if offset > len(data) {
			offset = len(data)
		}
		data = data[offset:]
		if limit >= 0 && limit < len(data) {
			data = data[:limit]
		}
	}
	return data, nil
}

func parseCompoundOrder(text string, cols []string) ([]compoundOrder, error) {
	var out []compoundOrder
	table := &Table{Columns: make([]Column, len(cols))}
	for i, name := range cols {
		table.Columns[i].Name = name
	}
	for _, part := range splitTopLevel(text) {
		term := strings.TrimSpace(part)
		desc := false
		nullsSet, nullsFirst := false, false
		if hasSuffixWord(term, "LAST") {
			before := strings.TrimSpace(term[:len(term)-4])
			if !hasSuffixWord(before, "NULLS") {
				return nil, fmt.Errorf("%w: NULLS LAST", ErrSyntax)
			}
			term = strings.TrimSpace(before[:len(before)-5])
			nullsSet = true
		} else if hasSuffixWord(term, "FIRST") {
			before := strings.TrimSpace(term[:len(term)-5])
			if !hasSuffixWord(before, "NULLS") {
				return nil, fmt.Errorf("%w: NULLS FIRST", ErrSyntax)
			}
			term = strings.TrimSpace(before[:len(before)-5])
			nullsSet, nullsFirst = true, true
		}
		if hasSuffixWord(term, "DESC") {
			desc = true
			term = strings.TrimSpace(term[:len(term)-4])
		} else if hasSuffixWord(term, "ASC") {
			term = strings.TrimSpace(term[:len(term)-3])
		}
		o := compoundOrder{col: -1, desc: desc, nullsSet: nullsSet, nullsFirst: nullsFirst}
		if n, err := strconv.Atoi(term); err == nil {
			if n < 1 || n > len(cols) {
				return nil, fmt.Errorf("%w: ORDER BY term out of range", ErrSyntax)
			}
			o.col = n - 1
		} else {
			e, err := parseExprText(term)
			if err != nil {
				return nil, err
			}
			if _, ok := e.(*qcol); !ok {
				return nil, fmt.Errorf("%w: ORDER BY term does not match any column in the result set", ErrSyntax)
			}
			if err := resolveExpr(e, table); err != nil {
				return nil, err
			}
			o.expr = e
		}
		out = append(out, o)
	}
	return out, nil
}

func dedupeCompoundRows(rows [][]Value) [][]Value {
	seen := make(map[string]bool, len(rows))
	out := rows[:0]
	for _, row := range rows {
		key := string(encodeRecord(row))
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, row)
	}
	return out
}
