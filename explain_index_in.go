package sqlite

import (
	"sort"
	"strconv"
	"strings"
)

type indexINTerm struct {
	col     int
	op      string
	lit     explainSimpleLit
	in      bool
	list    []explainSimpleLit
	between bool
}

type indexINOrder struct {
	n           int
	desc        bool
	reverse     bool
	limit       int64
	offset      int64
	hasLimit    bool
	hasOffset   bool
	limitParam  int
	offsetParam int
}

type indexINPreFilter struct {
	col  int
	lit  explainSimpleLit
	list []explainSimpleLit
}

type indexINSuffixPre struct {
	col    int
	lit    explainSimpleLit
	op     string
	cmpLit explainSimpleLit
}

func (o indexINOrder) regShift() int64 {
	if !o.hasLimit {
		return 0
	}
	if o.hasOffset {
		return 3
	}
	return 1
}

// indexSQLKeyword finds a keyword at parenthesis depth zero, ignoring quoted text.
func indexSQLKeyword(s, kw string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			j := i + 1
			for j < len(s) && s[j] != '\'' {
				j++
			}
			i = j
		case '(':
			depth++
		case ')':
			depth--
		default:
			if depth == 0 && i+len(kw) <= len(s) && strings.EqualFold(s[i:i+len(kw)], kw) {
				return i
			}
		}
	}
	return -1
}

func parseIndexINLimit(s string, paramBase int) (indexINOrder, bool) {
	var out indexINOrder
	parseOperand := func(raw string, param int) (int64, int, bool) {
		raw = strings.TrimSpace(raw)
		if raw == "?" {
			return 0, param, true
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		return v, 0, true
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return out, false
	}
	if at := strings.Index(s, ","); at >= 0 {
		left := strings.TrimSpace(s[:at])
		right := strings.TrimSpace(s[at+1:])
		if left == "" || right == "" || strings.Contains(right, ",") {
			return out, false
		}
		off, offParam, ok1 := parseOperand(left, paramBase+1)
		lim, limParam, ok2 := parseOperand(right, paramBase+2)
		if !ok1 || !ok2 || offParam == 0 && off < 0 {
			return out, false
		}
		out.offset, out.offsetParam = off, offParam
		out.limit, out.limitParam = lim, limParam
		out.hasOffset = true
		out.hasLimit = true
		return out, true
	}
	if at := indexSQLKeyword(s, " OFFSET "); at >= 0 {
		limitPart := strings.TrimSpace(s[:at])
		offsetPart := strings.TrimSpace(s[at+len(" OFFSET "):])
		if limitPart == "" || offsetPart == "" {
			return out, false
		}
		lim, limParam, ok1 := parseOperand(limitPart, paramBase+1)
		off, offParam, ok2 := parseOperand(offsetPart, paramBase+1)
		if !ok1 || !ok2 {
			return out, false
		}
		if limParam != 0 {
			offParam = 0
			if offsetPart == "?" {
				offParam = limParam + 1
			} else if _, err := strconv.ParseInt(offsetPart, 10, 64); err != nil {
				return out, false
			}
		}
		if offParam == 0 && off < 0 {
			return out, false
		}
		out.limit, out.limitParam = lim, limParam
		out.offset, out.offsetParam = off, offParam
		out.hasLimit = true
		out.hasOffset = true
		return out, true
	}
	if strings.ContainsAny(s, " ,;()+") {
		return out, false
	}
	lim, limParam, ok := parseOperand(s, paramBase+1)
	if !ok {
		return out, false
	}
	out.limit = lim
	out.limitParam = limParam
	out.hasLimit = true
	return out, true
}

func appendIndexINLimit(data [][]Value, order indexINOrder, row func(int, string, int64, int64, int64, Value, int64, string) []Value) ([][]Value, int, int) {
	zeroGotoAt, paramIfNotAt := -1, -1
	if !order.hasLimit {
		return data, zeroGotoAt, paramIfNotAt
	}
	if order.limitParam != 0 {
		data = append(data,
			row(len(data), "Variable", int64(order.limitParam), 1, 0, Null(), 0,
				"r[1]=parameter("+strconv.Itoa(order.limitParam)+")"),
			row(len(data)+1, "MustBeInt", 1, 0, 0, Null(), 0, "LIMIT counter"),
		)
		paramIfNotAt = len(data)
		data = append(data, row(len(data), "IfNot", 1, 0, 0, Null(), 0, ""))
	} else {
		data = append(data, row(len(data), "Integer", order.limit, 1, 0, Null(), 0,
			"r[1]="+strconv.FormatInt(order.limit, 10)+"; LIMIT counter"))
		if order.limit == 0 {
			zeroGotoAt = len(data)
			data = append(data, row(zeroGotoAt, "Goto", 0, 0, 0, Null(), 0, ""))
		}
	}
	if order.hasOffset {
		if order.offsetParam != 0 {
			data = append(data,
				row(len(data), "Variable", int64(order.offsetParam), 2, 0, Null(), 0,
					"r[2]=parameter("+strconv.Itoa(order.offsetParam)+")"),
				row(len(data)+1, "MustBeInt", 2, 0, 0, Null(), 0, "OFFSET counter"),
			)
		} else {
			data = append(data,
				row(len(data), "Integer", order.offset, 2, 0, Null(), 0,
					"r[2]="+strconv.FormatInt(order.offset, 10)),
				row(len(data)+1, "MustBeInt", 2, 0, 0, Null(), 0, "OFFSET counter"),
			)
		}
		data = append(data, row(len(data), "OffsetLimit", 1, 3, 2, Null(), 0,
			"if r[1]>0 then r[3]=r[1]+max(0,r[2]) else r[3]=(-1); LIMIT+OFFSET"))
	}
	return data, zeroGotoAt, paramIfNotAt
}

// explainIndexedINLoop builds the instruction list for an equality prefix on an
// index followed by one IN list on the next index column. C SQLite evaluates the
// IN list into an ephemeral index and runs a nested loop over the index.
func (db *DB) explainIndexedINLoop(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if colPart == "" || tblPart == "" || where == "" {
		return nil, false
	}
	if strings.ContainsAny(colPart, "()+") || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	for _, kw := range []string{" GROUP BY ", " HAVING ", " DISTINCT ", " UNION ", " INTERSECT ", " EXCEPT "} {
		if indexSQLKeyword(where, kw) >= 0 || indexFold(colPart, kw) >= 0 {
			return nil, false
		}
	}
	var order indexINOrder
	var orderCols []int
	var orderPart string
	hasOrder := false
	if at := indexSQLKeyword(where, " ORDER BY "); at >= 0 {
		hasOrder = true
		orderPart = strings.TrimSpace(where[at+len(" ORDER BY "):])
		where = strings.TrimSpace(where[:at])
		if at := indexSQLKeyword(orderPart, " LIMIT "); at >= 0 {
			limitPart := strings.TrimSpace(orderPart[at+len(" LIMIT "):])
			base := strings.Count(where, "?") + strings.Count(orderPart[:at], "?")
			orderPart = strings.TrimSpace(orderPart[:at])
			var ok bool
			order, ok = parseIndexINLimit(limitPart, base)
			if !ok {
				return nil, false
			}
		}
	} else if at := indexSQLKeyword(where, " LIMIT "); at >= 0 {
		limitPart := strings.TrimSpace(where[at+len(" LIMIT "):])
		base := strings.Count(where[:at], "?")
		where = strings.TrimSpace(where[:at])
		var ok bool
		order, ok = parseIndexINLimit(limitPart, base)
		if !ok {
			return nil, false
		}
	}
	tab, err := db.Table(strings.Trim(tblPart, "`\"[]"))
	if err != nil || tab == nil || tab.Virtual || tab.WithoutRowid {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range splitSQLList(colPart) {
			name = strings.TrimSpace(name)
			if dot := strings.LastIndex(name, "."); dot >= 0 {
				name = name[dot+1:]
			}
			name = strings.Trim(strings.TrimSpace(name), "`\"[]")
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 || at == tab.RowidAlias {
				return nil, false
			}
			src = append(src, at)
		}
	}
	if len(src) == 0 {
		return nil, false
	}
	if hasOrder {
		descSeen, ascSeen := false, false
		for _, raw := range splitSQLList(orderPart) {
			raw = strings.TrimSpace(raw)
			upper := strings.ToUpper(raw)
			if strings.HasSuffix(upper, " DESC") {
				descSeen = true
				raw = strings.TrimSpace(raw[:len(raw)-len(" DESC")])
			} else {
				ascSeen = true
				if strings.HasSuffix(upper, " ASC") {
					raw = strings.TrimSpace(raw[:len(raw)-len(" ASC")])
				}
			}
			if descSeen && ascSeen {
				return nil, false
			}
			if raw == "" || strings.ContainsAny(raw, "()+") {
				return nil, false
			}
			if dot := strings.LastIndex(raw, "."); dot >= 0 {
				raw = raw[dot+1:]
			}
			raw = strings.Trim(strings.TrimSpace(raw), "`\"[]")
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(raw) {
					col = i
					break
				}
			}
			if col < 0 {
				return nil, false
			}
			orderCols = append(orderCols, col)
		}
		order.n = len(orderCols)
		if order.n == 0 {
			return nil, false
		}
		order.desc = descSeen
	}
	type term = indexINTerm
	var terms []term
	for _, part := range splitAndWithBetween(where) {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, false
		}
		if bi := indexFold(part, " BETWEEN "); bi > 0 {
			if indexFold(part, " NOT BETWEEN ") >= 0 {
				return nil, false
			}
			name := strings.TrimSpace(part[:bi])
			rest := strings.TrimSpace(part[bi+len(" BETWEEN "):])
			ai := indexFold(rest, " AND ")
			if ai < 0 {
				return nil, false
			}
			lo, ok1 := parseExplainSimpleLit(strings.TrimSpace(rest[:ai]))
			hi, ok2 := parseExplainSimpleLit(strings.TrimSpace(rest[ai+len(" AND "):]))
			if !ok1 || !ok2 || lo.op == "" || hi.op == "" || lo.op == "Null" || hi.op == "Null" {
				return nil, false
			}
			if dot := strings.LastIndex(name, "."); dot >= 0 {
				name = name[dot+1:]
			}
			name = strings.Trim(strings.TrimSpace(name), "`\"[]")
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					col = i
					break
				}
			}
			if col < 0 {
				return nil, false
			}
			terms = append(terms,
				term{col: col, op: ">=", lit: lo, between: true},
				term{col: col, op: "<=", lit: hi, between: true})
			continue
		}
		if ii := indexFold(part, " IN "); ii > 0 {
			if indexFold(part, " NOT IN ") >= 0 {
				return nil, false
			}
			name := strings.TrimSpace(part[:ii])
			rhs := strings.TrimSpace(part[ii+len(" IN "):])
			if dot := strings.LastIndex(name, "."); dot >= 0 {
				name = name[dot+1:]
			}
			name = strings.Trim(strings.TrimSpace(name), "`\"[]")
			if name == "" || len(rhs) < 2 || rhs[0] != '(' || rhs[len(rhs)-1] != ')' {
				return nil, false
			}
			var list []explainSimpleLit
			for _, raw := range splitSQLList(rhs[1 : len(rhs)-1]) {
				lit, ok := parseExplainSimpleLit(strings.TrimSpace(raw))
				if !ok || lit.op == "" {
					return nil, false
				}
				list = append(list, lit)
			}
			if len(list) == 0 {
				return nil, false
			}
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					col = i
					break
				}
			}
			if col < 0 {
				return nil, false
			}
			terms = append(terms, term{col: col, in: true, list: list})
			continue
		}
		op := ""
		split := -1
		for _, cand := range []string{">=", "<=", "<>", "!=", ">", "<", "="} {
			if at := strings.Index(part, cand); at > 0 {
				op = cand
				split = at
				break
			}
		}
		if split <= 0 {
			return nil, false
		}
		name := strings.TrimSpace(part[:split])
		if dot := strings.LastIndex(name, "."); dot >= 0 {
			name = name[dot+1:]
		}
		name = strings.Trim(strings.TrimSpace(name), "`\"[]")
		lit, ok := parseExplainSimpleLit(strings.TrimSpace(part[split+len(op):]))
		if !ok || lit.op == "" || lit.op == "Null" {
			return nil, false
		}
		col := -1
		for i, c := range tab.Columns {
			if foldName(c.Name) == foldName(name) {
				col = i
				break
			}
		}
		if col < 0 {
			return nil, false
		}
		terms = append(terms, term{col: col, op: op, lit: lit})
	}
	indexes, err := db.Indexes()
	if err != nil {
		return nil, false
	}
	colPos := func(idx *Index, col int) int {
		for i, name := range idx.Columns {
			if col >= 0 && col < len(tab.Columns) && foldName(name) == foldName(tab.Columns[col].Name) {
				return i
			}
		}
		return -1
	}
	var chosen *Index
	chosenCovering := false
	prefixN, inCol := 0, -1
	var prefixLits []explainSimpleLit
	var suffixLits []explainSimpleLit
	var inList []explainSimpleLit
	var inLists [][]explainSimpleLit
	var residualTerms []term
	var rangeTerm *term
	var rangeUpper *term
	var preFilters []indexINPreFilter
	var suffixPre []indexINSuffixPre
	for _, idx := range indexes {
		if idx == nil || foldName(idx.TblName) != foldName(tab.Name) || len(idx.Columns) < 2 {
			continue
		}
		bad := false
		for i := range idx.Columns {
			if i < len(idx.Desc) && idx.Desc[i] {
				bad = true
			}
			if i < len(idx.Collations) && idx.Collations[i] != "" && !strings.EqualFold(idx.Collations[i], "BINARY") {
				bad = true
			}
		}
		if bad {
			continue
		}
		eq := map[int]explainSimpleLit{}
		inAt := map[int][]explainSimpleLit{}
		suffixPre = nil
		var residuals []term
		for _, t := range terms {
			pos := colPos(idx, t.col)
			if t.in {
				if pos < 0 {
					continue
				}
				inAt[pos] = t.list
				continue
			}
			if t.op != "=" {
				residuals = append(residuals, t)
				continue
			}
			if pos < 0 {
				continue
			}
			eq[pos] = t.lit
		}
		var pre []indexINPreFilter
		for pos, lit := range eq {
			list, ok := inAt[pos]
			if !ok {
				continue
			}
			col := -1
			for ci, c := range tab.Columns {
				if foldName(c.Name) == foldName(idx.Columns[pos]) {
					col = ci
					break
				}
			}
			if col < 0 || lit.op == "" || lit.op == "Null" {
				pre = nil
				break
			}
			pre = append(pre, indexINPreFilter{col: col, lit: lit, list: list})
			residuals = append(residuals, term{col: col, op: "=", lit: lit})
			delete(eq, pos)
		}
		if len(pre) > 1 {
			pre = nil
		}
		p := 0
		for p < len(idx.Columns) {
			if _, ok := eq[p]; !ok {
				break
			}
			p++
		}
		if p >= len(idx.Columns) {
			continue
		}
		list, ok := inAt[p]
		if !ok {
			continue
		}
		if len(inAt) >= 2 {
			n := len(inAt)
			if p+n > len(idx.Columns) {
				continue
			}
			lists := make([][]explainSimpleLit, n)
			okLists := true
			for i := 0; i < n; i++ {
				list, ok := inAt[p+i]
				if !ok {
					okLists = false
					break
				}
				lists[i] = list
			}
			s := 0
			for pos := p + n; pos < len(idx.Columns); pos++ {
				if _, ok := eq[pos]; !ok {
					break
				}
				s++
			}
			if !okLists || len(eq) != p+s || len(terms) != p+n+s+len(residuals) {
				continue
			}
			rangePos := p + n + s
			var rangeAfter *term
			rangeUpper = nil
			filteredResiduals := make([]term, 0, len(residuals))
			for _, rt := range residuals {
				pos := colPos(idx, rt.col)
				if pos == rangePos && rangeAfter == nil &&
					(rt.op == ">" || rt.op == ">=" || rt.op == "<" || rt.op == "<=") {
					rtCopy := rt
					rangeAfter = &rtCopy
					continue
				}
				if pos == rangePos && rangeAfter != nil {
					if rangeUpper == nil {
						aLower := rangeAfter.op == ">" || rangeAfter.op == ">="
						bLower := rt.op == ">" || rt.op == ">="
						aUpper := rangeAfter.op == "<" || rangeAfter.op == "<="
						bUpper := rt.op == "<" || rt.op == "<="
						if aLower && bUpper {
							rtCopy := rt
							rangeUpper = &rtCopy
							continue
						}
						if bLower && aUpper {
							old := *rangeAfter
							rtCopy := rt
							rangeAfter = &rtCopy
							rangeUpper = &old
							continue
						}
					}
					filteredResiduals = append(filteredResiduals, rt)
					continue
				}
				if pos >= 0 && pos < p+n {
					filteredResiduals = append(filteredResiduals, rt)
					continue
				}
				if pos >= p+n && pos < rangePos {
					if len(suffixPre) == 0 && (rt.op == ">" || rt.op == ">=" || rt.op == "<" || rt.op == "<=" || rt.op == "=" || rt.op == "<>" || rt.op == "!=") {
						suffixPre = append(suffixPre, indexINSuffixPre{col: rt.col, lit: eq[pos], op: rt.op, cmpLit: rt.lit})
						continue
					}
					okLists = false
					break
				}
				filteredResiduals = append(filteredResiduals, rt)
			}
			if !okLists {
				continue
			}
			candCovering := true
			for _, c := range src {
				if colPos(idx, c) < 0 {
					candCovering = false
					break
				}
			}
			if candCovering {
				for _, rt := range filteredResiduals {
					if colPos(idx, rt.col) < 0 {
						candCovering = false
						break
					}
				}
			}
			if chosen != nil {
				if p < prefixN || p == prefixN && (chosenCovering || !candCovering) {
					continue
				}
			}
			chosen = idx
			chosenCovering = candCovering
			prefixN = p
			inCol = -1
			preFilters = pre
			suffixPre = append([]indexINSuffixPre(nil), suffixPre...)
			prefixLits = nil
			for i := 0; i < p; i++ {
				prefixLits = append(prefixLits, eq[i])
			}
			inLists = lists
			suffixLits = nil
			for i := 0; i < s; i++ {
				suffixLits = append(suffixLits, eq[p+n+i])
			}
			residualTerms = append([]term(nil), filteredResiduals...)
			rangeTerm = rangeAfter
			continue
		}
		if len(inAt) != 1 {
			continue
		}
		s := 0
		for pos := p + 1; pos < len(idx.Columns); pos++ {
			if _, ok := eq[pos]; !ok {
				break
			}
			s++
		}
		if len(eq) != p+s || len(inAt) != 1 {
			continue
		}
		var rangeAfter, rangeUpperAfter *term
		filteredResiduals := make([]term, 0, len(residuals))
		rangeOK := true
		for _, rt := range residuals {
			pos := colPos(idx, rt.col)
			if pos >= p+1 && pos < p+1+s {
				if len(suffixPre) == 0 && (rt.op == ">" || rt.op == ">=" || rt.op == "<" || rt.op == "<=" || rt.op == "=" || rt.op == "<>" || rt.op == "!=") {
					suffixPre = append(suffixPre, indexINSuffixPre{col: rt.col, lit: eq[pos], op: rt.op, cmpLit: rt.lit})
					continue
				}
				rangeOK = false
				break
			}
			if pos == p+1 {
				if rt.op != ">" && rt.op != ">=" && rt.op != "<" && rt.op != "<=" {
					rangeOK = false
					break
				}
				if rangeAfter == nil {
					rtCopy := rt
					rangeAfter = &rtCopy
					continue
				}
				if rangeUpperAfter == nil {
					aLower := rangeAfter.op == ">" || rangeAfter.op == ">="
					bLower := rt.op == ">" || rt.op == ">="
					aUpper := rangeAfter.op == "<" || rangeAfter.op == "<="
					bUpper := rt.op == "<" || rt.op == "<="
					if aLower && bUpper {
						rtCopy := rt
						rangeUpperAfter = &rtCopy
						continue
					}
					if bLower && aUpper {
						old := *rangeAfter
						rtCopy := rt
						rangeAfter = &rtCopy
						rangeUpperAfter = &old
						continue
					}
				}
				filteredResiduals = append(filteredResiduals, rt)
				continue
			}
			filteredResiduals = append(filteredResiduals, rt)
		}
		if !rangeOK {
			continue
		}
		if rangeAfter != nil && s > 0 {
			continue
		}
		if len(terms) != p+1+s+len(residuals) {
			continue
		}
		if len(residuals) > 1 {
			col0 := residuals[0].col
			for _, rt := range residuals[1:] {
				if rt.col != col0 {
					col0 = -1
					break
				}
			}
			if col0 < 0 {
				continue
			}
		}
		candCovering := true
		for _, c := range src {
			if colPos(idx, c) < 0 {
				candCovering = false
				break
			}
		}
		if candCovering {
			for _, rt := range filteredResiduals {
				if colPos(idx, rt.col) < 0 {
					candCovering = false
					break
				}
			}
		}
		if chosen != nil {
			if p < prefixN || p == prefixN && (chosenCovering || !candCovering) {
				continue
			}
		}
		chosen = idx
		chosenCovering = candCovering
		prefixN = p
		inCol = -1
		suffixPre = append([]indexINSuffixPre(nil), suffixPre...)
		for i, name := range idx.Columns {
			if i == p {
				for ci, c := range tab.Columns {
					if foldName(c.Name) == foldName(name) {
						inCol = ci
						break
					}
				}
			}
		}
		prefixLits = nil
		for i := 0; i < p; i++ {
			prefixLits = append(prefixLits, eq[i])
		}
		suffixLits = nil
		for i := p + 1; i <= p+s; i++ {
			suffixLits = append(suffixLits, eq[i])
		}
		inList = list
		inLists = nil
		residualTerms = append([]term(nil), filteredResiduals...)
		if rangeAfter != nil {
			rtCopy := *rangeAfter
			rangeTerm = &rtCopy
		} else {
			rangeTerm = nil
		}
		if rangeUpperAfter != nil {
			rtCopy := *rangeUpperAfter
			rangeUpper = &rtCopy
		} else {
			rangeUpper = nil
		}
	}
	if chosen == nil || inLists == nil && inCol < 0 {
		return nil, false
	}
	idx := chosen
	p := prefixN
	suffixN := len(suffixLits)
	if order.n > 0 {
		start := colPos(idx, orderCols[0])
		if start < 0 {
			return nil, false
		}
		for i, col := range orderCols {
			if colPos(idx, col) != start+i {
				return nil, false
			}
		}
		end := start + order.n - 1
		if start > p {
			// Only an equality-pinned suffix is constant enough to order on
			// its own. An IN column or a later varying column needs a sort.
			if start < p+len(inLists) || end >= p+len(inLists)+suffixN {
				return nil, false
			}
		}
		order.reverse = order.desc && start <= p && end >= p
	}
	// Determine whether the index covers the projection.
	covering := true
	for _, c := range src {
		if colPos(idx, c) < 0 {
			covering = false
			break
		}
	}
	if covering {
		for _, rt := range residualTerms {
			if colPos(idx, rt.col) < 0 {
				covering = false
				break
			}
		}
	}
	if inLists != nil {
		return db.explainIndexedINMulti(tab, idx, p, prefixLits, inLists, suffixLits, rangeTerm, rangeUpper, src, covering, residualTerms, preFilters, suffixPre, order)
	}
	residualN := len(residualTerms)
	preBase := order.regShift()
	suffixConstReg, suffixCmpReg := int64(0), int64(0)
	shift := preBase
	if len(suffixPre) == 1 {
		suffixConstReg = preBase + 1
		suffixCmpReg = preBase + 2
		shift = preBase + 2
	}
	indexCursor := int64(1)
	inCursor := int64(2)
	if order.n > 0 {
		indexCursor = 2
		inCursor = 3
	}
	inColReg := int64(p+1) + shift
	subReg := int64(p+suffixN+2) + shift
	if rangeTerm != nil {
		if len(suffixPre) == 1 {
			return nil, false
		}
		subReg++
	}
	litReg := subReg + 1
	recReg := subReg + 2
	outBase := subReg + 3
	if len(suffixPre) == 1 {
		litReg = suffixConstReg
		recReg = subReg + 1
		outBase = subReg + 2
	} else if residualN == 1 {
		outBase = subReg + 5
	} else if residualN > 1 {
		outBase = subReg + 4 + int64(residualN)
	}
	aff := tab.Columns[inCol].affinity
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	keyCols := len(idx.Columns) + 1
	keyFmt := "k(" + strconv.Itoa(keyCols) + strings.Repeat(",", keyCols) + ")"
	reverseRange := order.reverse && rangeTerm != nil
	rewindOp, nextOp := "Rewind", "Next"
	seekOp, idxOp := "SeekGE", "IdxGT"
	if order.reverse {
		rewindOp, nextOp = "Last", "Prev"
		seekOp, idxOp = "SeekLE", "IdxLT"
	}
	data := [][]Value{}
	initAt := len(data)
	data = append(data, row(0, "Init", 0, 0, 0, Null(), 0, "Start at 0"))
	if order.n > 0 {
		data = append(data, row(len(data), "Noop", 1, int64(order.n+1+len(src)), 0, Null(), 0, ""))
	}
	zeroGotoAt := -1
	paramIfNotAt := -1
	data, zeroGotoAt, paramIfNotAt = appendIndexINLimit(data, order, row)
	suffixHaltAt := -1
	suffixHaltSym := ""
	if len(suffixPre) == 1 {
		sp := suffixPre[0]
		preStart := len(data)
		data = append(data, row(preStart, sp.lit.op, sp.lit.p1, suffixConstReg, sp.lit.p3, sp.lit.p4, 0,
			"r["+strconv.FormatInt(suffixConstReg, 10)+"]="+sp.lit.text))
		aff := tab.Columns[sp.col].affinity
		at := preStart + 1
		if aff != affBlob {
			data = append(data, row(at, "Affinity", suffixConstReg, 1, 0, Text(explainINAffinity(aff)), 0,
				"affinity(r["+strconv.FormatInt(suffixConstReg, 10)+"])"))
			at++
		}
		opcode, sym := "Ne", "!="
		switch sp.op {
		case ">":
			opcode, sym = "Le", "<="
		case ">=":
			opcode, sym = "Lt", "<"
		case "<":
			opcode, sym = "Ge", ">="
		case "<=":
			opcode, sym = "Gt", ">"
		case "<>", "!=":
			opcode, sym = "Eq", "=="
		}
		p5 := int64(81)
		switch aff {
		case affText:
			p5 = 82
		case affNumeric:
			p5 = 83
		case affInteger:
			p5 = 84
		case affReal:
			p5 = 85
		}
		suffixHaltAt = at
		suffixHaltSym = sym
		data = append(data, row(at, opcode, suffixCmpReg, 0, suffixConstReg, Text("BINARY-8"), p5,
			"if r["+strconv.FormatInt(suffixConstReg, 10)+"]"+sym+"r["+strconv.FormatInt(suffixCmpReg, 10)+"] goto "))
	}
	if !covering {
		data = append(data, row(len(data), "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(len(tab.Columns))), 0,
			"root="+strconv.FormatInt(int64(tab.RootPage), 10)+" iDb=0; "+tab.Name))
	}
	indexP5 := int64(2)
	if rangeTerm != nil {
		indexP5 = 0
	}
	data = append(data, row(len(data), "OpenRead", indexCursor, int64(idx.RootPage), 0, Text(keyFmt), indexP5,
		"root="+strconv.FormatInt(int64(idx.RootPage), 10)+" iDb=0; "+idx.Name))
	for i, lit := range prefixLits {
		reg := int64(i+1) + shift
		data = append(data, row(len(data), lit.op, lit.p1, reg, lit.p3, lit.p4, 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+lit.text))
	}
	inStart := len(data)
	data = append(data,
		row(inStart, "BeginSubrtn", 0, subReg, 0, Null(), 0,
			"r["+strconv.FormatInt(subReg, 10)+"]=NULL"),
	)
	onceAt := inStart + 1
	data = append(data,
		row(onceAt, "Once", 0, 0, 0, Null(), 0, ""),
		row(onceAt+1, "OpenEphemeral", inCursor, 1, 0, Text("k(1,B)"), 0, "nColumn=1; RHS of IN operator"),
	)
	for _, lit := range inList {
		a := len(data)
		data = append(data,
			row(a, lit.op, lit.p1, litReg, lit.p3, lit.p4, 0,
				"r["+strconv.FormatInt(litReg, 10)+"]="+lit.text),
			row(a+1, "MakeRecord", litReg, 1, recReg, Text(explainINAffinity(aff)), 0,
				"r["+strconv.FormatInt(recReg, 10)+"]=mkrec(r["+strconv.FormatInt(litReg, 10)+"])"),
			row(a+2, "IdxInsert", inCursor, recReg, litReg, Int(1), 0,
				"key=r["+strconv.FormatInt(recReg, 10)+"]"),
		)
	}
	data = append(data, row(len(data), "NullRow", inCursor, 0, 0, Null(), 0, ""))
	retAt := len(data)
	data = append(data, row(retAt, "Return", subReg, int64(onceAt), 1, Null(), 0, ""))
	// Patch the Once target now that Return exists.
	data[onceAt][3] = Int(int64(retAt))
	rewindAt := len(data)
	data = append(data, row(rewindAt, rewindOp, inCursor, 0, 0, Null(), 0, ""))
	loopStart := len(data)
	data = append(data, row(loopStart, "Column", inCursor, 0, inColReg, Null(), 0,
		"r["+strconv.FormatInt(inColReg, 10)+"]= cursor "+strconv.FormatInt(inCursor, 10)+" column 0"))
	isNullAt := len(data)
	data = append(data, row(isNullAt, "IsNull", inColReg, 0, 0, Null(), 0,
		"if r["+strconv.FormatInt(inColReg, 10)+"]==NULL goto "))
	if p > 0 {
		data = append(data, row(len(data), "SeekHit", indexCursor, 0, int64(p), Null(), 0,
			"set 0<=seekHit<="+strconv.Itoa(p)))
	}
	rangeReg := int64(p+2) + shift
	var reverseUpper, reverseLower *term
	if reverseRange {
		if rangeTerm.op == "<" || rangeTerm.op == "<=" {
			reverseUpper = rangeTerm
		} else {
			reverseLower = rangeTerm
		}
		if rangeUpper != nil {
			if rangeUpper.op == "<" || rangeUpper.op == "<=" {
				reverseUpper = rangeUpper
			} else {
				reverseLower = rangeUpper
			}
		}
		if reverseUpper != nil {
			lit := reverseUpper.lit
			data = append(data, row(len(data), lit.op, lit.p1, rangeReg, lit.p3, lit.p4, 0,
				"r["+strconv.FormatInt(rangeReg, 10)+"]="+lit.text))
		}
	} else if rangeTerm != nil {
		lit := rangeTerm.lit
		data = append(data, row(len(data), lit.op, lit.p1, rangeReg, lit.p3, lit.p4, 0,
			"r["+strconv.FormatInt(rangeReg, 10)+"]="+lit.text))
	}
	for j, lit := range suffixLits {
		reg := int64(p+2+j) + shift
		data = append(data, row(len(data), lit.op, lit.p1, reg, lit.p3, lit.p4, 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+lit.text))
	}
	keyStart := int64(1) + shift
	affCodeFor := func(a affinity) string {
		switch a {
		case affText:
			return "B"
		case affBlob:
			return "A"
		default:
			return "C"
		}
	}
	affStart, affCount := inColReg, int64(1)
	affCode := ""
	prefixNeedsAffinity := false
	for i := 0; i < p; i++ {
		col := -1
		for ci, c := range tab.Columns {
			if foldName(c.Name) == foldName(idx.Columns[i]) {
				col = ci
				break
			}
		}
		if col >= 0 && explainLiteralNeedsAffinity(prefixLits[i], tab.Columns[col].affinity) {
			prefixNeedsAffinity = true
			break
		}
	}
	if (rangeUpper != nil && p > 0) || prefixNeedsAffinity {
		affStart, affCount = keyStart, int64(p+1)
		allBlob := true
		for i := 0; i < p; i++ {
			col := -1
			for ci, c := range tab.Columns {
				if foldName(c.Name) == foldName(idx.Columns[i]) {
					col = ci
					break
				}
			}
			if col >= 0 {
				a := tab.Columns[col].affinity
				if a != affBlob {
					allBlob = false
				}
				affCode += affCodeFor(a)
			}
		}
		if aff != affBlob {
			allBlob = false
		}
		affCode += affCodeFor(aff)
		if allBlob {
			affCode = ""
		}
	} else if aff != affBlob {
		affCode = affCodeFor(aff)
	}
	if affCode != "" {
		comment := "affinity(r[" + strconv.FormatInt(affStart, 10) + "])"
		if affCount > 1 {
			comment = "affinity(r[" + strconv.FormatInt(affStart, 10) + ".." + strconv.FormatInt(affStart+affCount-1, 10) + "])"
		}
		data = append(data, row(len(data), "Affinity", affStart, affCount, 0, Text(affCode), 0, comment))
	}
	seekGEAt := len(data)
	baseKeys := int64(p + 1 + suffixN)
	keyCount := baseKeys
	seekKeys := keyCount
	idxKeys := keyCount
	keyComment := func(n int64) string {
		if n == 1 {
			return "key=r[" + strconv.FormatInt(keyStart, 10) + "]"
		}
		return "key=r[" + strconv.FormatInt(keyStart, 10) + ".." + strconv.FormatInt(keyStart+n-1, 10) + "]"
	}
	seekComment := keyComment(keyCount)
	idxComment := seekComment
	idxAt := seekGEAt + 1
	nextSeekAt := idxAt
	if reverseRange {
		seekOp = "SeekLE"
		seekKeys = baseKeys
		if reverseUpper != nil {
			if reverseUpper.op == "<" {
				seekOp = "SeekLT"
			}
			seekKeys = baseKeys + 1
		}
		idxKeys = baseKeys + 1
		idxOp = "IdxLE"
		if reverseLower != nil && reverseLower.op == ">=" {
			idxOp = "IdxLT"
		}
		seekComment = keyComment(seekKeys)
		idxComment = keyComment(idxKeys)
		data = append(data, row(seekGEAt, seekOp, indexCursor, 0, keyStart, Int(seekKeys), 0, seekComment))
		idxAt = seekGEAt + 1
		if reverseLower != nil {
			lit := reverseLower.lit
			data = append(data, row(len(data), lit.op, lit.p1, rangeReg, lit.p3, lit.p4, 0,
				"r["+strconv.FormatInt(rangeReg, 10)+"]="+lit.text))
			idxAt++
		} else {
			data = append(data, row(len(data), "Null", 0, rangeReg, 0, Null(), 0,
				"r["+strconv.FormatInt(rangeReg, 10)+"]=NULL"))
			idxAt++
		}
		nextSeekAt = idxAt
		data = append(data, row(idxAt, idxOp, indexCursor, 0, keyStart, Int(idxKeys), 0, idxComment))
	} else {
		if rangeTerm != nil {
			keyCount++
			seekComment = keyComment(keyCount)
			idxComment = keyComment(keyCount - 1)
			switch rangeTerm.op {
			case ">":
				seekOp = "SeekGT"
			case ">=":
				seekOp = "SeekGE"
			case "<":
				seekOp = "SeekLT"
				idxOp = "IdxGE"
			case "<=":
				seekOp = "SeekLE"
				idxOp = "IdxGE"
			}
			seekKeys = keyCount
			idxKeys = keyCount - 1
			if rangeUpper != nil {
				idxKeys = keyCount
				idxComment = keyComment(idxKeys)
				idxOp = "IdxGT"
				if rangeUpper.op == "<" {
					idxOp = "IdxGE"
				}
			}
		}
		data = append(data, row(seekGEAt, seekOp, indexCursor, 0, keyStart, Int(seekKeys), 0, seekComment))
		idxAt = seekGEAt + 1
		nextSeekAt = idxAt
		if rangeUpper != nil {
			lit := rangeUpper.lit
			data = append(data, row(len(data), lit.op, lit.p1, rangeReg, lit.p3, lit.p4, 0,
				"r["+strconv.FormatInt(rangeReg, 10)+"]="+lit.text))
			idxAt = len(data)
			nextSeekAt = idxAt
		}
		data = append(data, row(idxAt, idxOp, indexCursor, 0, keyStart, Int(idxKeys), 0, idxComment))
	}
	if p > 0 {
		data = append(data, row(len(data), "SeekHit", indexCursor, baseKeys, baseKeys, Null(), 0,
			"set "+strconv.FormatInt(baseKeys, 10)+"<=seekHit<="+strconv.FormatInt(baseKeys, 10)))
	}
	if !covering {
		data = append(data, row(len(data), "DeferredSeek", indexCursor, 0, 0, Null(), 0,
			"Move 0 to "+strconv.FormatInt(indexCursor, 10)+".rowid if needed"))
	}
	residualJumpAt := make([]int, len(residualTerms))
	residualComment := make([]string, len(residualTerms))
	for i, rt := range residualTerms {
		colReg := subReg + 3
		litReg := subReg + 4 + int64(i)
		pos := colPos(idx, rt.col)
		if pos >= 0 {
			data = append(data, row(len(data), "Column", indexCursor, int64(pos), colReg, Null(), 0,
				"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
		} else {
			data = append(data, row(len(data), "Column", 0, int64(rt.col), colReg, Null(), 0,
				"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(rt.col)))
		}
		if tab.Columns[rt.col].affinity == affReal {
			data = append(data, row(len(data), "RealAffinity", colReg, 0, 0, Null(), 0, ""))
		}
		opcode := "Ne"
		switch rt.op {
		case ">":
			opcode = "Le"
		case ">=":
			opcode = "Lt"
		case "<":
			opcode = "Ge"
		case "<=":
			opcode = "Gt"
		case "<>", "!=":
			opcode = "Eq"
		}
		p5 := int64(81)
		switch tab.Columns[rt.col].affinity {
		case affText:
			p5 = 82
		case affNumeric:
			p5 = 83
		case affInteger:
			p5 = 84
		case affReal:
			p5 = 85
		}
		sym := "!="
		switch rt.op {
		case ">":
			sym = "<="
		case ">=":
			sym = "<"
		case "<":
			sym = ">="
		case "<=":
			sym = ">"
		case "<>", "!=":
			sym = "=="
		}
		residualJumpAt[i] = len(data)
		residualComment[i] = "if r[" + strconv.FormatInt(colReg, 10) + "]" + sym + "r[" + strconv.FormatInt(litReg, 10) + "] goto "
		data = append(data, row(len(data), opcode, litReg, 0, colReg, Text("BINARY-8"), p5,
			residualComment[i]))
	}
	ifPosAt := -1
	if order.hasOffset {
		ifPosAt = len(data)
		data = append(data, row(ifPosAt, "IfPos", 2, 0, 1, Null(), 0,
			"if r[2]>0 then r[2]-=1, goto "))
	}
	for i, c := range src {
		reg := outBase + int64(i)
		pos := colPos(idx, c)
		if pos >= 0 {
			data = append(data, row(len(data), "Column", indexCursor, int64(pos), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
		} else {
			data = append(data, row(len(data), "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(len(data), "RealAffinity", reg, 0, 0, Null(), 0, ""))
		}
	}
	out := "output=r[" + strconv.FormatInt(outBase, 10) + "]"
	if len(src) > 1 {
		out = "output=r[" + strconv.FormatInt(outBase, 10) + ".." + strconv.FormatInt(outBase+int64(len(src))-1, 10) + "]"
	}
	data = append(data, row(len(data), "ResultRow", outBase, int64(len(src)), 0, Null(), 0, out))
	decrAt := -1
	if order.hasLimit {
		decrAt = len(data)
		data = append(data, row(decrAt, "DecrJumpZero", 1, 0, 0, Null(), 0,
			"if (--r[1])==0 goto "))
	}
	nextIndexAt := len(data)
	data = append(data, row(nextIndexAt, nextOp, indexCursor, int64(nextSeekAt), 0, Null(), 0, ""))
	ifNoHopeAt := -1
	if p > 0 {
		ifNoHopeAt = len(data)
		data = append(data, row(ifNoHopeAt, "IfNoHope", indexCursor, 0, keyStart, Int(int64(p)), 0,
			"key=r["+strconv.FormatInt(keyStart, 10)+"]"))
		if p > 1 {
			data[ifNoHopeAt][7] = Text("key=r[" + strconv.FormatInt(keyStart, 10) + ".." + strconv.FormatInt(keyStart+int64(p)-1, 10) + "]")
		}
	}
	outerNextAt := len(data)
	data = append(data, row(outerNextAt, nextOp, inCursor, int64(loopStart), 0, Null(), 0, ""))
	haltAt := len(data)
	data = append(data, row(haltAt, "Halt", 0, 0, 0, Null(), 0, ""))
	txAt := len(data)
	data = append(data, row(txAt, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	if len(suffixPre) == 1 {
		lit := suffixPre[0].cmpLit
		data = append(data, row(len(data), lit.op, lit.p1, suffixCmpReg, lit.p3, lit.p4, 0,
			"r["+strconv.FormatInt(suffixCmpReg, 10)+"]="+lit.text))
	}
	for i, rt := range residualTerms {
		litReg := subReg + 4 + int64(i)
		data = append(data, row(len(data), rt.lit.op, rt.lit.p1, litReg, rt.lit.p3, rt.lit.p4, 0,
			"r["+strconv.FormatInt(litReg, 10)+"]="+rt.lit.text))
	}
	data = append(data, row(len(data), "Goto", 0, 1, 0, Null(), 0, ""))
	// Patch addresses.
	data[initAt][3] = Int(int64(txAt))
	data[initAt][7] = Text("Start at " + strconv.Itoa(txAt))
	data[rewindAt][3] = Int(int64(haltAt))
	data[isNullAt][3] = Int(int64(outerNextAt))
	if ifNoHopeAt >= 0 {
		data[seekGEAt][3] = Int(int64(ifNoHopeAt))
		data[idxAt][3] = Int(int64(ifNoHopeAt))
		data[ifNoHopeAt][3] = Int(int64(haltAt))
	} else {
		data[seekGEAt][3] = Int(int64(outerNextAt))
		data[idxAt][3] = Int(int64(outerNextAt))
	}
	data[isNullAt][7] = Text("if r[" + strconv.FormatInt(inColReg, 10) + "]==NULL goto " + strconv.Itoa(outerNextAt))
	if ifPosAt >= 0 {
		data[ifPosAt][3] = Int(int64(nextIndexAt))
		data[ifPosAt][7] = Text("if r[2]>0 then r[2]-=1, goto " + strconv.Itoa(nextIndexAt) + "; OFFSET")
	}
	if decrAt >= 0 {
		data[decrAt][3] = Int(int64(haltAt))
		data[decrAt][7] = Text("if (--r[1])==0 goto " + strconv.Itoa(haltAt))
	}
	if zeroGotoAt >= 0 {
		data[zeroGotoAt][3] = Int(int64(haltAt))
	}
	if paramIfNotAt >= 0 {
		data[paramIfNotAt][3] = Int(int64(haltAt))
	}
	if suffixHaltAt >= 0 {
		data[suffixHaltAt][3] = Int(int64(haltAt))
		data[suffixHaltAt][7] = Text("if r[" + strconv.FormatInt(suffixConstReg, 10) + "]" + suffixHaltSym +
			"r[" + strconv.FormatInt(suffixCmpReg, 10) + "] goto " + strconv.Itoa(haltAt))
	}
	for i, at := range residualJumpAt {
		data[at][3] = Int(int64(nextIndexAt))
		data[at][7] = Text(residualComment[i] + strconv.Itoa(nextIndexAt))
	}
	return data, true
}

func explainLiteralNeedsAffinity(lit explainSimpleLit, aff affinity) bool {
	switch aff {
	case affText:
		return lit.op != "String8" && lit.op != "Blob" && lit.op != "Null"
	case affNumeric, affInteger, affReal:
		return lit.op == "String8" || lit.op == "Int64"
	}
	return false
}

// explainIndexedINMulti builds the nested index loop for an equality prefix and
// three or more IN lists on the following index columns.
func (db *DB) explainIndexedINMulti(tab *Table, idx *Index, p int, prefixLits []explainSimpleLit, lists [][]explainSimpleLit, suffixLits []explainSimpleLit, rangeTerm, rangeUpper *indexINTerm, src []int, covering bool, residuals []indexINTerm, pre []indexINPreFilter, suffixPre []indexINSuffixPre, order indexINOrder) ([][]Value, bool) {
	n := len(lists)
	if n < 2 || len(pre) > 1 || len(suffixPre) > 1 || len(pre) > 0 && len(suffixPre) > 0 {
		return nil, false
	}
	preBase := order.regShift()
	preShift := int64(0)
	var preLitRegs []int64
	if len(pre) == 1 {
		preShift = preBase + 1 + int64(len(pre[0].list))
		preLitRegs = make([]int64, len(pre[0].list))
		for i := range preLitRegs {
			preLitRegs[i] = preBase + 2 + int64(i)
		}
	}
	suffixPreShift := int64(0)
	var suffixConstReg, suffixCmpReg int64
	if len(suffixPre) == 1 {
		suffixPreShift = preBase + 2
		suffixConstReg = preBase + 1
		suffixCmpReg = preBase + 2
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	rewindOp, nextOp := "Rewind", "Next"
	seekOp, idxOp := "SeekGE", "IdxGT"
	if order.reverse {
		rewindOp, nextOp = "Last", "Prev"
		seekOp, idxOp = "SeekLE", "IdxLT"
	}
	affs := make([]affinity, n)
	for i := 0; i < n; i++ {
		col := -1
		for ci, c := range tab.Columns {
			if foldName(c.Name) == foldName(idx.Columns[p+i]) {
				col = ci
				break
			}
		}
		if col < 0 {
			return nil, false
		}
		affs[i] = tab.Columns[col].affinity
	}
	shift := order.regShift()
	if len(pre) == 1 {
		shift = preShift
	} else if len(suffixPre) == 1 {
		shift = suffixPreShift
	}
	indexCursor := int64(1)
	eph := make([]int64, n)
	for i := range eph {
		eph[i] = int64(2 + i)
	}
	if order.n > 0 {
		indexCursor = 2
		for i := range eph {
			eph[i] = int64(3 + i)
		}
	}
	inCol := make([]int64, n)
	subs := make([]int64, n)
	lits := make([]int64, n)
	recs := make([]int64, n)
	suffixN := len(suffixLits)
	rangeN := 0
	if rangeTerm != nil {
		rangeN = 1
	}
	firstSub := int64(p+n+suffixN+rangeN+1) + shift
	for i := 0; i < n; i++ {
		inCol[i] = int64(p+1+i) + shift
		if i == 0 {
			subs[i] = firstSub
		} else if len(suffixPre) == 1 && i == 1 {
			subs[i] = subs[i-1] + 2
		} else {
			subs[i] = subs[i-1] + 3
		}
		lits[i] = subs[i] + 1
		recs[i] = subs[i] + 2
	}
	if len(suffixPre) == 1 && n > 0 {
		lits[0] = suffixConstReg
		recs[0] = subs[0] + 1
	}
	residualN := len(residuals)
	type residualUnit struct {
		col     int
		between bool
		idxs    []int
		litRegs []int64
		pos     int
	}
	units := make([]residualUnit, 0, residualN)
	for i := 0; i < residualN; {
		if residuals[i].between {
			if i+1 >= residualN || !residuals[i+1].between || residuals[i+1].col != residuals[i].col {
				return nil, false
			}
			units = append(units, residualUnit{col: residuals[i].col, between: true, idxs: []int{i, i + 1}})
			i += 2
			continue
		}
		units = append(units, residualUnit{col: residuals[i].col, idxs: []int{i}})
		i++
	}
	for i := range units {
		pos := -1
		for j, name := range idx.Columns {
			if units[i].col >= 0 && units[i].col < len(tab.Columns) && foldName(name) == foldName(tab.Columns[units[i].col].Name) {
				pos = j
				break
			}
		}
		units[i].pos = pos
	}
	sort.SliceStable(units, func(i, j int) bool {
		ri, rj := units[i].pos, units[j].pos
		if ri < 0 {
			ri = 1 << 30
		}
		if rj < 0 {
			rj = 1 << 30
		}
		return ri < rj
	})
	colReg := firstSub + int64(3*n)
	if len(suffixPre) == 1 {
		colReg--
	}
	nextLit := colReg + 1
	var litVals []explainSimpleLit
	var litRegs []int64
	allocLit := func(lit explainSimpleLit) int64 {
		for i, v := range litVals {
			if sameExplainLit(v, lit) {
				return litRegs[i]
			}
		}
		reg := nextLit
		nextLit++
		litVals = append(litVals, lit)
		litRegs = append(litRegs, reg)
		return reg
	}
	for _, pf := range pre {
		for j, v := range pf.list {
			litVals = append(litVals, v)
			litRegs = append(litRegs, preLitRegs[j])
		}
	}
	if len(suffixPre) == 1 {
		litVals = append(litVals, suffixPre[0].cmpLit)
		litRegs = append(litRegs, suffixCmpReg)
	}
	betweenGapUsed := false
	for i := range units {
		if units[i].between {
			if !betweenGapUsed {
				nextLit++ // C reserves one register for the first BETWEEN layout
				betweenGapUsed = true
			}
			units[i].litRegs = append(units[i].litRegs,
				allocLit(residuals[units[i].idxs[0]].lit),
				allocLit(residuals[units[i].idxs[1]].lit))
			continue
		}
		units[i].litRegs = append(units[i].litRegs, allocLit(residuals[units[i].idxs[0]].lit))
	}
	outBase := colReg
	if residualN > 0 {
		outBase = nextLit
	}
	keyCols := len(idx.Columns) + 1
	keyFmt := "k(" + strconv.Itoa(keyCols) + strings.Repeat(",", keyCols) + ")"
	keyStart := int64(1) + shift
	baseKeys := int64(p + n + suffixN)
	keyCount := baseKeys + int64(rangeN)
	rangeReg := int64(p+n+suffixN+1) + shift
	keyComment := "key=r[" + strconv.FormatInt(keyStart, 10) + ".." + strconv.FormatInt(keyStart+keyCount-1, 10) + "]"
	indexP5 := int64(2)
	if rangeTerm != nil {
		indexP5 = 0
	}
	data := [][]Value{}
	initAt := len(data)
	data = append(data, row(0, "Init", 0, 0, 0, Null(), 0, "Start at 0"))
	if order.n > 0 {
		data = append(data, row(len(data), "Noop", 1, int64(order.n+1+len(src)), 0, Null(), 0, ""))
	}
	zeroGotoAt := -1
	paramIfNotAt := -1
	data, zeroGotoAt, paramIfNotAt = appendIndexINLimit(data, order, row)
	suffixHaltAt := -1
	suffixHaltSym := ""
	if len(suffixPre) == 1 {
		sp := suffixPre[0]
		preStart := len(data)
		data = append(data, row(preStart, sp.lit.op, sp.lit.p1, suffixConstReg, sp.lit.p3, sp.lit.p4, 0,
			"r["+strconv.FormatInt(suffixConstReg, 10)+"]="+sp.lit.text))
		aff := tab.Columns[sp.col].affinity
		at := preStart + 1
		if aff != affBlob {
			data = append(data, row(at, "Affinity", suffixConstReg, 1, 0, Text(explainINAffinity(aff)), 0,
				"affinity(r["+strconv.FormatInt(suffixConstReg, 10)+"])"))
			at++
		}
		opcode, sym := "Ne", "!="
		switch sp.op {
		case ">":
			opcode, sym = "Le", "<="
		case ">=":
			opcode, sym = "Lt", "<"
		case "<":
			opcode, sym = "Ge", ">="
		case "<=":
			opcode, sym = "Gt", ">"
		case "<>", "!=":
			opcode, sym = "Eq", "=="
		}
		p5 := int64(81)
		switch aff {
		case affText:
			p5 = 82
		case affNumeric:
			p5 = 83
		case affInteger:
			p5 = 84
		case affReal:
			p5 = 85
		}
		suffixHaltAt = at
		suffixHaltSym = sym
		data = append(data, row(at, opcode, suffixCmpReg, 0, suffixConstReg, Text("BINARY-8"), p5,
			"if r["+strconv.FormatInt(suffixConstReg, 10)+"]"+sym+"r["+strconv.FormatInt(suffixCmpReg, 10)+"] goto "))
	}
	preHaltAt := -1
	if len(pre) == 1 {
		pf := pre[0]
		preStart := len(data)
		preLen := 2 + len(pf.list)
		aff := tab.Columns[pf.col].affinity
		if aff != affBlob {
			preLen++
		}
		data = append(data,
			row(preStart, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
			row(preStart+1, pf.lit.op, pf.lit.p1, int64(preBase+1), pf.lit.p3, pf.lit.p4, 0,
				"r["+strconv.FormatInt(int64(preBase+1), 10)+"]="+pf.lit.text),
		)
		at := preStart + 2
		if aff != affBlob {
			data = append(data, row(at, "Affinity", int64(preBase+1), 1, 0, Text(explainINAffinity(aff)), 0,
				"affinity(r["+strconv.FormatInt(int64(preBase+1), 10)+"])"))
			at++
		}
		trueCode, cmpCode := int64(65), int64(81)
		switch aff {
		case affText:
			trueCode, cmpCode = 66, 82
		case affNumeric:
			trueCode, cmpCode = 67, 83
		case affInteger:
			trueCode, cmpCode = 68, 84
		case affReal:
			if db.ExplainINCopyAffinity {
				trueCode, cmpCode = 67, 83
			} else {
				trueCode, cmpCode = 69, 85
			}
		}
		for j := range pf.list {
			reg := preLitRegs[j]
			if j == len(pf.list)-1 {
				preHaltAt = at + j
				data = append(data, row(at+j, "Ne", int64(preBase+1), 0, reg, Text("BINARY-8"), cmpCode,
					"if r["+strconv.FormatInt(reg, 10)+"]!=r["+strconv.FormatInt(int64(preBase+1), 10)+"] goto "))
			} else {
				data = append(data, row(at+j, "Eq", int64(preBase+1), int64(preStart+preLen), reg, Text("BINARY-8"), trueCode,
					"if r["+strconv.FormatInt(reg, 10)+"]==r["+strconv.FormatInt(int64(preBase+1), 10)+"] goto "+strconv.Itoa(preStart+preLen)))
			}
		}
	}
	if !covering {
		data = append(data, row(len(data), "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(len(tab.Columns))), 0,
			"root="+strconv.FormatInt(int64(tab.RootPage), 10)+" iDb=0; "+tab.Name))
	}
	data = append(data, row(len(data), "OpenRead", indexCursor, int64(idx.RootPage), 0, Text(keyFmt), indexP5,
		"root="+strconv.FormatInt(int64(idx.RootPage), 10)+" iDb=0; "+idx.Name))
	for i, lit := range prefixLits {
		reg := int64(i+1) + shift
		data = append(data, row(len(data), lit.op, lit.p1, reg, lit.p3, lit.p4, 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+lit.text))
	}
	loops := make([]int, n)
	rewinds := make([]int, n)
	nulls := make([]int, n)
	for level := 0; level < n; level++ {
		start := len(data)
		data = append(data, row(start, "BeginSubrtn", 0, subs[level], 0, Null(), 0,
			"r["+strconv.FormatInt(subs[level], 10)+"]=NULL"))
		onceAt := len(data)
		data = append(data,
			row(onceAt, "Once", 0, 0, 0, Null(), 0, ""),
			row(onceAt+1, "OpenEphemeral", eph[level], 1, 0, Text("k(1,B)"), 0, "nColumn=1; RHS of IN operator"),
		)
		for _, lit := range lists[level] {
			a := len(data)
			data = append(data,
				row(a, lit.op, lit.p1, lits[level], lit.p3, lit.p4, 0,
					"r["+strconv.FormatInt(lits[level], 10)+"]="+lit.text),
				row(a+1, "MakeRecord", lits[level], 1, recs[level], Text(explainINAffinity(affs[level])), 0,
					"r["+strconv.FormatInt(recs[level], 10)+"]=mkrec(r["+strconv.FormatInt(lits[level], 10)+"])"),
				row(a+2, "IdxInsert", eph[level], recs[level], lits[level], Int(1), 0,
					"key=r["+strconv.FormatInt(recs[level], 10)+"]"),
			)
		}
		data = append(data, row(len(data), "NullRow", eph[level], 0, 0, Null(), 0, ""))
		retAt := len(data)
		data = append(data, row(retAt, "Return", subs[level], int64(onceAt), 1, Null(), 0, ""))
		data[onceAt][3] = Int(int64(retAt))
		if level > 0 {
			// The previous level jumps to this level's Rewind.
		}
		rewinds[level] = len(data)
		data = append(data, row(len(data), rewindOp, eph[level], 0, 0, Null(), 0, ""))
		loops[level] = len(data)
		data = append(data, row(len(data), "Column", eph[level], 0, inCol[level], Null(), 0,
			"r["+strconv.FormatInt(inCol[level], 10)+"]= cursor "+strconv.FormatInt(eph[level], 10)+" column 0"))
		nulls[level] = len(data)
		data = append(data, row(len(data), "IsNull", inCol[level], 0, 0, Null(), 0,
			"if r["+strconv.FormatInt(inCol[level], 10)+"]==NULL goto "))
		if p > 0 || level > 0 {
			data = append(data, row(len(data), "SeekHit", indexCursor, 0, int64(p+level), Null(), 0,
				"set 0<=seekHit<="+strconv.Itoa(p+level)))
		}
	}
	for i, lit := range suffixLits {
		reg := int64(p+n+1+i) + shift
		data = append(data, row(len(data), lit.op, lit.p1, reg, lit.p3, lit.p4, 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+lit.text))
	}
	var reverseUpper, reverseLower *indexINTerm
	if order.reverse && rangeTerm != nil {
		if rangeTerm.op == "<" || rangeTerm.op == "<=" {
			reverseUpper = rangeTerm
		} else {
			reverseLower = rangeTerm
		}
		if rangeUpper != nil {
			if rangeUpper.op == "<" || rangeUpper.op == "<=" {
				reverseUpper = rangeUpper
			} else {
				reverseLower = rangeUpper
			}
		}
		if reverseUpper != nil {
			lit := reverseUpper.lit
			data = append(data, row(len(data), lit.op, lit.p1, rangeReg, lit.p3, lit.p4, 0,
				"r["+strconv.FormatInt(rangeReg, 10)+"]="+lit.text))
		}
	} else if rangeTerm != nil {
		switch rangeTerm.op {
		case ">", ">=":
			lit := rangeTerm.lit
			data = append(data, row(len(data), lit.op, lit.p1, rangeReg, lit.p3, lit.p4, 0,
				"r["+strconv.FormatInt(rangeReg, 10)+"]="+lit.text))
		case "<", "<=":
			data = append(data, row(len(data), "Null", 0, rangeReg, 0, Null(), 0,
				"r["+strconv.FormatInt(rangeReg, 10)+"]=NULL"))
		}
	}
	prefixNeedsAffinity := false
	for i := 0; i < p; i++ {
		col := -1
		for ci, c := range tab.Columns {
			if foldName(c.Name) == foldName(idx.Columns[i]) {
				col = ci
				break
			}
		}
		if col >= 0 && explainLiteralNeedsAffinity(prefixLits[i], tab.Columns[col].affinity) {
			prefixNeedsAffinity = true
			break
		}
	}
	affList := affs
	affStart := int64(0)
	firstAff, lastAff := -1, -1
	if prefixNeedsAffinity {
		affList = make([]affinity, 0, p+n)
		for i := 0; i < p; i++ {
			col := -1
			for ci, c := range tab.Columns {
				if foldName(c.Name) == foldName(idx.Columns[i]) {
					col = ci
					break
				}
			}
			if col >= 0 {
				affList = append(affList, tab.Columns[col].affinity)
			}
		}
		affList = append(affList, affs...)
		affStart = keyStart
		firstAff = 0
		lastAff = len(affList) - 1
		for lastAff >= 0 && affList[lastAff] == affBlob {
			lastAff--
		}
	} else {
		for i, a := range affs {
			if a != affBlob {
				if firstAff < 0 {
					firstAff = i
				}
				lastAff = i
			}
		}
		if firstAff >= 0 {
			affStart = inCol[firstAff]
		}
	}
	if firstAff >= 0 && lastAff >= firstAff {
		affCode := ""
		for _, a := range affList[firstAff : lastAff+1] {
			switch a {
			case affText:
				affCode += "B"
			case affBlob:
				affCode += "A"
			default:
				affCode += "C"
			}
		}
		comment := "affinity(r[" + strconv.FormatInt(affStart, 10) + "])"
		if lastAff > firstAff {
			comment = "affinity(r[" + strconv.FormatInt(affStart, 10) + ".." + strconv.FormatInt(affStart+int64(lastAff-firstAff), 10) + "])"
		}
		data = append(data, row(len(data), "Affinity", affStart, int64(lastAff-firstAff+1), 0, Text(affCode), 0, comment))
	}
	seekGEAt := len(data)
	idxAt := seekGEAt + 1
	nextSeekAt := seekGEAt + 1
	if order.reverse && rangeTerm != nil {
		seekKeys := baseKeys
		seekOp = "SeekLE"
		if reverseUpper != nil {
			if reverseUpper.op == "<" {
				seekOp = "SeekLT"
			}
			seekKeys = baseKeys + 1
		}
		idxKeys := baseKeys + 1
		idxOp = "IdxLE"
		if reverseLower != nil && reverseLower.op == ">=" {
			idxOp = "IdxLT"
		}
		seekComment := "key=r[" + strconv.FormatInt(keyStart, 10) + ".." + strconv.FormatInt(keyStart+seekKeys-1, 10) + "]"
		idxComment := "key=r[" + strconv.FormatInt(keyStart, 10) + ".." + strconv.FormatInt(keyStart+idxKeys-1, 10) + "]"
		data = append(data, row(seekGEAt, seekOp, indexCursor, 0, keyStart, Int(seekKeys), 0, seekComment))
		idxAt = seekGEAt + 1
		if reverseLower != nil {
			lit := reverseLower.lit
			data = append(data, row(len(data), lit.op, lit.p1, rangeReg, lit.p3, lit.p4, 0,
				"r["+strconv.FormatInt(rangeReg, 10)+"]="+lit.text))
			idxAt++
		} else {
			data = append(data, row(len(data), "Null", 0, rangeReg, 0, Null(), 0,
				"r["+strconv.FormatInt(rangeReg, 10)+"]=NULL"))
			idxAt++
		}
		nextSeekAt = idxAt
		data = append(data,
			row(idxAt, idxOp, indexCursor, 0, keyStart, Int(idxKeys), 0, idxComment),
			row(idxAt+1, "SeekHit", indexCursor, baseKeys, baseKeys, Null(), 0,
				"set "+strconv.FormatInt(baseKeys, 10)+"<=seekHit<="+strconv.FormatInt(baseKeys, 10)),
		)
	} else if rangeTerm == nil {
		data = append(data,
			row(seekGEAt, seekOp, indexCursor, 0, keyStart, Int(keyCount), 0, keyComment),
			row(seekGEAt+1, idxOp, indexCursor, 0, keyStart, Int(keyCount), 0, keyComment),
			row(seekGEAt+2, "SeekHit", indexCursor, keyCount, keyCount, Null(), 0,
				"set "+strconv.FormatInt(keyCount, 10)+"<=seekHit<="+strconv.FormatInt(keyCount, 10)),
		)
	} else if rangeUpper != nil {
		seekOp = "SeekGT"
		if rangeTerm.op == ">=" {
			seekOp = "SeekGE"
		}
		idxOp = "IdxGT"
		if rangeUpper.op == "<" {
			idxOp = "IdxGE"
		}
		data = append(data, row(seekGEAt, seekOp, indexCursor, 0, keyStart, Int(keyCount), 0, keyComment))
		lit := rangeUpper.lit
		data = append(data, row(len(data), lit.op, lit.p1, rangeReg, lit.p3, lit.p4, 0,
			"r["+strconv.FormatInt(rangeReg, 10)+"]="+lit.text))
		idxAt = seekGEAt + 2
		nextSeekAt = idxAt
		data = append(data,
			row(len(data), idxOp, indexCursor, 0, keyStart, Int(keyCount), 0, keyComment),
			row(len(data)+1, "SeekHit", indexCursor, baseKeys, baseKeys, Null(), 0,
				"set "+strconv.FormatInt(baseKeys, 10)+"<=seekHit<="+strconv.FormatInt(baseKeys, 10)),
		)
	} else {
		seekOp = "SeekGT"
		idxOp = "IdxGT"
		idxKeys := baseKeys
		idxComment := "key=r[" + strconv.FormatInt(keyStart, 10) + ".." + strconv.FormatInt(keyStart+baseKeys-1, 10) + "]"
		switch rangeTerm.op {
		case ">=":
			seekOp = "SeekGE"
		case "<":
			idxOp = "IdxGE"
			idxKeys = keyCount
			idxComment = keyComment
		case "<=":
			idxOp = "IdxGT"
			idxKeys = keyCount
			idxComment = keyComment
		}
		data = append(data, row(seekGEAt, seekOp, indexCursor, 0, keyStart, Int(keyCount), 0, keyComment))
		if rangeTerm.op == "<" || rangeTerm.op == "<=" {
			lit := rangeTerm.lit
			data = append(data, row(len(data), lit.op, lit.p1, rangeReg, lit.p3, lit.p4, 0,
				"r["+strconv.FormatInt(rangeReg, 10)+"]="+lit.text))
			idxAt = seekGEAt + 2
			nextSeekAt = idxAt
		}
		data = append(data,
			row(len(data), idxOp, indexCursor, 0, keyStart, Int(idxKeys), 0, idxComment),
			row(len(data)+1, "SeekHit", indexCursor, baseKeys, baseKeys, Null(), 0,
				"set "+strconv.FormatInt(baseKeys, 10)+"<=seekHit<="+strconv.FormatInt(baseKeys, 10)),
		)
	}
	if !covering {
		data = append(data, row(len(data), "DeferredSeek", indexCursor, 0, 0, Null(), 0,
			"Move 0 to "+strconv.FormatInt(indexCursor, 10)+".rowid if needed"))
	}
	residualJumpAt := make([]int, residualN)
	residualComment := make([]string, residualN)
	emitResidual := func(rt indexINTerm, orig int, litReg int64) {
		opcode := "Ne"
		sym := "!="
		switch rt.op {
		case ">":
			opcode, sym = "Le", "<="
		case ">=":
			opcode, sym = "Lt", "<"
		case "<":
			opcode, sym = "Ge", ">="
		case "<=":
			opcode, sym = "Gt", ">"
		case "<>", "!=":
			opcode, sym = "Eq", "=="
		}
		p5 := int64(81)
		switch tab.Columns[rt.col].affinity {
		case affText:
			p5 = 82
		case affNumeric:
			p5 = 83
		case affInteger:
			p5 = 84
		case affReal:
			p5 = 85
		}
		residualJumpAt[orig] = len(data)
		residualComment[orig] = "if r[" + strconv.FormatInt(colReg, 10) + "]" + sym + "r[" + strconv.FormatInt(litReg, 10) + "] goto "
		data = append(data, row(len(data), opcode, litReg, 0, colReg, Text("BINARY-8"), p5, residualComment[orig]))
	}
	for _, u := range units {
		if u.pos >= 0 {
			data = append(data, row(len(data), "Column", indexCursor, int64(u.pos), colReg, Null(), 0,
				"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(u.pos)))
		} else {
			data = append(data, row(len(data), "Column", 0, int64(u.col), colReg, Null(), 0,
				"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(u.col)))
		}
		if tab.Columns[u.col].affinity == affReal {
			data = append(data, row(len(data), "RealAffinity", colReg, 0, 0, Null(), 0, ""))
		}
		if u.between {
			emitResidual(residuals[u.idxs[0]], u.idxs[0], u.litRegs[0])
			emitResidual(residuals[u.idxs[1]], u.idxs[1], u.litRegs[1])
			continue
		}
		emitResidual(residuals[u.idxs[0]], u.idxs[0], u.litRegs[0])
	}
	ifPosAt := -1
	if order.hasOffset {
		ifPosAt = len(data)
		data = append(data, row(ifPosAt, "IfPos", 2, 0, 1, Null(), 0,
			"if r[2]>0 then r[2]-=1, goto "))
	}
	for i, c := range src {
		reg := outBase + int64(i)
		pos := -1
		for j, name := range idx.Columns {
			if c >= 0 && c < len(tab.Columns) && foldName(name) == foldName(tab.Columns[c].Name) {
				pos = j
				break
			}
		}
		if pos >= 0 {
			data = append(data, row(len(data), "Column", indexCursor, int64(pos), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
		} else {
			data = append(data, row(len(data), "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(len(data), "RealAffinity", reg, 0, 0, Null(), 0, ""))
		}
	}
	out := "output=r[" + strconv.FormatInt(outBase, 10) + "]"
	if len(src) > 1 {
		out = "output=r[" + strconv.FormatInt(outBase, 10) + ".." + strconv.FormatInt(outBase+int64(len(src))-1, 10) + "]"
	}
	data = append(data, row(len(data), "ResultRow", outBase, int64(len(src)), 0, Null(), 0, out))
	decrAt := -1
	if order.hasLimit {
		decrAt = len(data)
		data = append(data, row(decrAt, "DecrJumpZero", 1, 0, 0, Null(), 0,
			"if (--r[1])==0 goto "))
	}
	nextIndexAt := len(data)
	data = append(data, row(nextIndexAt, nextOp, indexCursor, int64(nextSeekAt), 0, Null(), 0, ""))
	ifNoHope := make([]int, n)
	nexts := make([]int, n)
	for level := n - 1; level >= 0; level-- {
		keyN := int64(p + level)
		comment := "key=r[" + strconv.FormatInt(keyStart, 10) + "]"
		if keyN > 1 {
			comment = "key=r[" + strconv.FormatInt(keyStart, 10) + ".." + strconv.FormatInt(keyStart+keyN-1, 10) + "]"
		}
		if p > 0 || level > 0 {
			ifNoHope[level] = len(data)
			data = append(data, row(len(data), "IfNoHope", indexCursor, 0, keyStart, Int(keyN), 0, comment))
		} else {
			ifNoHope[level] = -1
		}
		nexts[level] = len(data)
		data = append(data, row(len(data), nextOp, eph[level], int64(loops[level]), 0, Null(), 0, ""))
	}
	haltAt := len(data)
	data = append(data, row(haltAt, "Halt", 0, 0, 0, Null(), 0, ""))
	txAt := len(data)
	data = append(data, row(txAt, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	writtenLit := make(map[int64]bool)
	if len(suffixPre) == 1 {
		lit := suffixPre[0].cmpLit
		writtenLit[suffixCmpReg] = true
		data = append(data, row(len(data), lit.op, lit.p1, suffixCmpReg, lit.p3, lit.p4, 0,
			"r["+strconv.FormatInt(suffixCmpReg, 10)+"]="+lit.text))
	}
	for _, pf := range pre {
		for j, lit := range pf.list {
			reg := preLitRegs[j]
			if writtenLit[reg] {
				continue
			}
			writtenLit[reg] = true
			data = append(data, row(len(data), lit.op, lit.p1, reg, lit.p3, lit.p4, 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+lit.text))
		}
	}
	for _, u := range units {
		for i, orig := range u.idxs {
			litReg := u.litRegs[i]
			if writtenLit[litReg] {
				continue
			}
			writtenLit[litReg] = true
			rt := residuals[orig]
			data = append(data, row(len(data), rt.lit.op, rt.lit.p1, litReg, rt.lit.p3, rt.lit.p4, 0,
				"r["+strconv.FormatInt(litReg, 10)+"]="+rt.lit.text))
		}
	}
	data = append(data, row(len(data), "Goto", 0, 1, 0, Null(), 0, ""))
	data[initAt][3] = Int(int64(txAt))
	data[initAt][7] = Text("Start at " + strconv.Itoa(txAt))
	// The outer Rewind exits the whole loop, and each nested Rewind exits to
	// the next outer IfNoHope.
	data[rewinds[0]][3] = Int(int64(haltAt))
	for level := 1; level < n; level++ {
		target := ifNoHope[level-1]
		if target < 0 {
			target = nexts[level-1]
		}
		data[rewinds[level]][3] = Int(int64(target))
	}
	for level := 0; level < n; level++ {
		data[nulls[level]][3] = Int(int64(nexts[level]))
		data[nulls[level]][7] = Text("if r[" + strconv.FormatInt(inCol[level], 10) + "]==NULL goto " + strconv.Itoa(nexts[level]))
	}
	data[seekGEAt][3] = Int(int64(ifNoHope[n-1]))
	data[idxAt][3] = Int(int64(ifNoHope[n-1]))
	for level := 0; level < n; level++ {
		if ifNoHope[level] < 0 {
			continue
		}
		target := haltAt
		if level > 0 {
			target = ifNoHope[level-1]
			if target < 0 {
				target = nexts[level-1]
			}
		}
		data[ifNoHope[level]][3] = Int(int64(target))
	}
	if ifPosAt >= 0 {
		data[ifPosAt][3] = Int(int64(nextIndexAt))
		data[ifPosAt][7] = Text("if r[2]>0 then r[2]-=1, goto " + strconv.Itoa(nextIndexAt) + "; OFFSET")
	}
	if decrAt >= 0 {
		data[decrAt][3] = Int(int64(haltAt))
		data[decrAt][7] = Text("if (--r[1])==0 goto " + strconv.Itoa(haltAt))
	}
	if zeroGotoAt >= 0 {
		data[zeroGotoAt][3] = Int(int64(haltAt))
	}
	if paramIfNotAt >= 0 {
		data[paramIfNotAt][3] = Int(int64(haltAt))
	}
	if preHaltAt >= 0 {
		data[preHaltAt][3] = Int(int64(haltAt))
		reg := data[preHaltAt][4].Int
		data[preHaltAt][7] = Text("if r[" + strconv.FormatInt(int64(reg), 10) + "]!=" +
			"r[" + strconv.FormatInt(int64(preBase+1), 10) + "] goto " + strconv.Itoa(haltAt) + "; end IN expr")
	}
	if suffixHaltAt >= 0 {
		data[suffixHaltAt][3] = Int(int64(haltAt))
		data[suffixHaltAt][7] = Text("if r[" + strconv.FormatInt(suffixConstReg, 10) + "]" + suffixHaltSym +
			"r[" + strconv.FormatInt(suffixCmpReg, 10) + "] goto " + strconv.Itoa(haltAt))
	}
	for i, at := range residualJumpAt {
		data[at][3] = Int(int64(nextIndexAt))
		data[at][7] = Text(residualComment[i] + strconv.Itoa(nextIndexAt))
	}
	return data, true
}
