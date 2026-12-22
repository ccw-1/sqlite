package sqlite

import (
	"sort"
)

// loadTableRowCounts reads the table row count recorded in sqlite_stat1. Any
// row for the table carries it, usually the first index row.
func (db *DB) loadTableRowCounts() map[string]int64 {
	tab, err := db.tableLookup("sqlite_stat1")
	if err != nil || tab == nil || tab.RootPage == 0 {
		return nil
	}
	out := make(map[string]int64)
	_ = db.scanTable(tab, func(rowid int64, vals []Value) error {
		if len(vals) < 3 {
			return nil
		}
		fields := splitStatFields(vals[2].Text(EncUTF8))
		if len(fields) == 0 {
			return nil
		}
		out[foldName(vals[0].Text(EncUTF8))] = fields[0]
		return nil
	})
	return out
}

func splitStatFields(s string) []int64 {
	var out []int64
	n := int64(0)
	in := false
	for i := 0; i <= len(s); i++ {
		if i < len(s) && s[i] >= '0' && s[i] <= '9' {
			n = n*10 + int64(s[i]-'0')
			in = true
			continue
		}
		if in {
			out = append(out, n)
			n, in = 0, false
		}
	}
	return out
}

// reorderCommaJoin orders an inner join by table row count from sqlite_stat1.
// ON conditions are rescheduled to the level where all of their relations are
// bound. Outer, NATURAL and USING joins keep FROM order.
func (db *DB) reorderCommaJoin(q *selectQuery, ts []joinTable) ([]joinTable, error) {
	if len(ts) < 2 || len(q.corr) > 0 {
		return ts, nil
	}
	limit := len(q.from)
	for i, f := range q.from {
		if f.left || f.right || f.full {
			limit = i
			break
		}
	}
	if limit < 2 {
		return ts, nil
	}
	for i := 0; i < limit; i++ {
		f := q.from[i]
		if f.natural || len(f.using) > 0 {
			return ts, nil
		}
	}
	counts := db.loadTableRowCounts()
	if len(counts) == 0 {
		return db.reorderRowidProbe(q, ts, limit)
	}
	stats := db.loadIndexStats()
	indexes, _ := db.indexes()
	indexesByTable := make(map[string][]*Index)
	for _, idx := range indexes {
		indexesByTable[foldName(idx.Table)] = append(indexesByTable[foldName(idx.Table)], idx)
	}
	rows := make([]int64, limit)
	for i := 0; i < limit; i++ {
		if ts[i].tab == nil {
			return ts, nil
		}
		n, ok := counts[foldName(ts[i].tab.Name)]
		if !ok || n <= 0 {
			return db.reorderRowidProbe(q, ts, limit)
		}
		rows[i] = estimateFilteredRows(q, ts, i, n, stats, indexesByTable[foldName(ts[i].tab.Name)])
	}
	if limit == 2 {
		if order := db.joinCostOrder(q, ts, rows, counts, stats, indexesByTable); order != nil {
			return db.applyJoinOrder(q, ts, order, limit)
		}
	} else if limit >= 3 {
		if order := db.rowidChainOrder(q, ts, true); order != nil {
			return db.applyJoinOrder(q, ts, order, limit)
		}
	}
	order := make([]int, limit)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return rows[order[i]] < rows[order[j]] })
	changed := false
	for i := range order {
		if order[i] != i {
			changed = true
			break
		}
	}
	if !changed {
		return ts, nil
	}
	return db.applyJoinOrder(q, ts, order, limit)
}

// reorderRowidProbe applies the no-statistics rowid preference to a two-table
// inner join. The C library drives the relation that can probe the other
// relation's rowid and keeps the rowid relation inner.
func (db *DB) reorderRowidProbe(q *selectQuery, ts []joinTable, limit int) ([]joinTable, error) {
	if len(ts) >= 3 && limit == len(ts) {
		if order := db.rowidChainOrder(q, ts, false); order != nil {
			return db.applyJoinOrder(q, ts, order, limit)
		}
	}
	if len(ts) != 2 || limit != 2 {
		return ts, nil
	}
	order := db.rowidProbeOrder(q, ts)
	if order == nil {
		return ts, nil
	}
	return db.applyJoinOrder(q, ts, order, limit)
}

// rowidProbeOrder returns the order that makes a rowid equality probe the inner
// relation of a two-table join, or nil when the join has no unique rowid probe.
// It is only used when sqlite_stat1 has no statistics for the tables.
func (db *DB) rowidProbeOrder(q *selectQuery, ts []joinTable) []int {
	width := func(i int) int {
		if ts[i].tab != nil {
			return len(ts[i].tab.Columns)
		}
		return len(ts[i].names)
	}
	relation := func(idx int) int {
		for i := range ts {
			if idx >= ts[i].offset && idx < ts[i].offset+width(i) {
				return i
			}
		}
		return -1
	}
	rowidColumn := func(rel int, c *qcol) bool {
		if rel < 0 || ts[rel].tab == nil {
			return false
		}
		col := c.idx - ts[rel].offset
		if ts[rel].tab.RowidAlias >= 0 && col == ts[rel].tab.RowidAlias {
			return true
		}
		return col >= len(ts[rel].tab.Columns) && isRowidName(c.name)
	}
	type colKey struct {
		rel, col int
	}
	indexed := make(map[colKey]bool)
	indexes, _ := db.indexes()
	for rel := range ts {
		if ts[rel].tab == nil {
			continue
		}
		for _, idx := range indexes {
			if idx == nil || !idx.Supported || foldName(idx.Table) != foldName(ts[rel].tab.Name) {
				continue
			}
			if err := idx.resolve(ts[rel].tab); err != nil || len(idx.cols) == 0 {
				continue
			}
			indexed[colKey{rel: rel, col: idx.cols[0]}] = true
		}
	}
	literal := make(map[colKey]bool)
	regular := []int{0, 0}
	ranges := []int{0, 0}
	indexedRanges := []int{0, 0}
	rowidEq := []bool{false, false}
	var joins [][2]*qcol
	collect := func(e qexpr) {
		for _, term := range andTerms(e) {
			b, ok := term.(*qbin)
			if !ok {
				continue
			}
			if b.op != "=" && b.op != "==" {
				switch b.op {
				case ">", ">=", "<", "<=", "<>", "!=":
					l, lok := b.left.(*qcol)
					r, rok := b.right.(*qcol)
					var c *qcol
					switch {
					case lok && !hasColumnRef(b.right):
						c = l
					case rok && !hasColumnRef(b.left):
						c = r
					}
					if c != nil {
						if rel := relation(c.idx); rel >= 0 {
							ranges[rel]++
							if indexed[colKey{rel: rel, col: c.idx - ts[rel].offset}] {
								indexedRanges[rel]++
							}
						}
					}
				}
				continue
			}
			l, lok := b.left.(*qcol)
			r, rok := b.right.(*qcol)
			if lok && rok {
				joins = append(joins, [2]*qcol{l, r})
				continue
			}
			var c *qcol
			switch {
			case lok && !hasColumnRef(b.right):
				c = l
			case rok && !hasColumnRef(b.left):
				c = r
			default:
				continue
			}
			rel := relation(c.idx)
			if rel < 0 {
				continue
			}
			literal[colKey{rel: rel, col: c.idx - ts[rel].offset}] = true
			if rowidColumn(rel, c) {
				rowidEq[rel] = true
			} else {
				regular[rel]++
			}
		}
	}
	for i := range q.from {
		collect(q.from[i].on)
	}
	collect(q.where)
	if len(joins) != 1 {
		return nil
	}
	l, r := joins[0][0], joins[0][1]
	lr, rr := relation(l.idx), relation(r.idx)
	if lr < 0 || rr < 0 || lr == rr {
		return nil
	}
	leftRowid, rightRowid := rowidColumn(lr, l), rowidColumn(rr, r)
	if leftRowid == rightRowid {
		return nil
	}
	rowidRel, otherRel := lr, rr
	if rightRowid {
		rowidRel, otherRel = rr, lr
	}
	// A literal on the other side of a rowid join equality also pins the rowid.
	if leftRowid && literal[colKey{rel: rr, col: r.idx - ts[rr].offset}] {
		rowidEq[lr] = true
	}
	if rightRowid && literal[colKey{rel: lr, col: l.idx - ts[lr].offset}] {
		rowidEq[rr] = true
	}
	desired := otherRel
	if q.hasAggregate() {
		rowidScore, otherScore := regular[rowidRel], regular[otherRel]
		if rowidEq[rowidRel] {
			rowidScore += 2
		}
		if rowidScore > otherScore {
			desired = rowidRel
		}
	} else {
		eq := []int{regular[0], regular[1]}
		for i := 0; i < 2; i++ {
			if rowidEq[i] {
				eq[i]++
			}
		}
		switch {
		case eq[rowidRel] > eq[otherRel]:
			desired = rowidRel
		case eq[otherRel] > eq[rowidRel]:
			desired = otherRel
		case indexedRanges[rowidRel] > indexedRanges[otherRel]:
			desired = rowidRel
		case indexedRanges[otherRel] > indexedRanges[rowidRel]:
			desired = otherRel
		case ranges[rowidRel] > ranges[otherRel]:
			desired = rowidRel
		case ranges[otherRel] > ranges[rowidRel]:
			desired = otherRel
		case rowidEq[rowidRel]:
			desired = rowidRel
		case regular[otherRel] > 0:
			desired = otherRel
		case regular[rowidRel] > 0:
			desired = rowidRel
		}
	}
	if desired == 0 {
		return nil
	}
	return []int{1, 0}
}

func (db *DB) applyJoinOrder(q *selectQuery, ts []joinTable, order []int, limit int) ([]joinTable, error) {
	newTS := make([]joinTable, len(ts))
	newFrom := make([]fromItem, len(q.from))
	offset := 0
	for i, old := range order {
		jt := ts[old]
		jt.offset = offset
		newTS[i] = jt
		newFrom[i] = q.from[old]
		newFrom[i].on = nil
		if jt.tab != nil {
			offset += len(jt.tab.Columns)
		} else {
			offset += len(jt.names)
		}
	}
	for i := limit; i < len(ts); i++ {
		jt := ts[i]
		jt.offset = offset
		newTS[i] = jt
		newFrom[i] = q.from[i]
		if jt.tab != nil {
			offset += len(jt.tab.Columns)
		} else {
			offset += len(jt.names)
		}
	}
	addImpliedJoinConstraints(q, ts, limit)
	// Reschedule ON terms in the reordered inner prefix. ON terms on outer
	// joins keep their position and are only re-resolved.
	for old := 0; old < limit; old++ {
		for _, term := range andTerms(q.from[old].on) {
			last := -1
			walkColumnExprs(term, func(c *qcol) {
				if c.idx < 0 {
					return
				}
				for oldRel, jt := range ts {
					if oldRel >= limit {
						break
					}
					width := len(jt.names)
					if jt.tab != nil {
						width = len(jt.tab.Columns)
					}
					if c.idx >= jt.offset && c.idx < jt.offset+width {
						if p := orderPos(order, oldRel); p > last {
							last = p
						}
						break
					}
				}
			})
			if last <= 0 {
				q.where = andExpr(q.where, term)
			} else {
				newFrom[last].on = andExpr(newFrom[last].on, term)
			}
		}
	}
	q.from = newFrom
	for _, e := range q.items {
		resetColumnIdxs(e.expr)
	}
	resetColumnIdxs(q.where)
	for _, e := range q.group {
		resetColumnIdxs(e)
	}
	resetColumnIdxs(q.having)
	for i := range q.order {
		resetColumnIdxs(q.order[i].expr)
	}
	for i := range q.from {
		resetColumnIdxs(q.from[i].on)
	}
	if err := q.resolveJoin(newTS); err != nil {
		return ts, err
	}
	return newTS, nil
}

// addImpliedJoinConstraints propagates a constant equality or IN list across
// an inner-join equality. The C planner uses the same implication for the
// other relation's access path, so t.a = u.t_a with u.t_a = 1 also constrains
// t.a. The synthetic terms are ordinary predicates, so they must be true for
// every row the join can return.
func addImpliedJoinConstraints(q *selectQuery, ts []joinTable, limit int) {
	if len(ts) < 2 || limit < 2 {
		return
	}
	sourceWhere := q.where
	localCol := func(rel int, idx int) (int, bool) {
		jt := &ts[rel]
		w := 0
		if jt.tab != nil {
			w = len(jt.tab.Columns)
		} else {
			w = len(jt.names)
		}
		if idx < jt.offset || idx >= jt.offset+w {
			return 0, false
		}
		return idx - jt.offset, true
	}
	colName := func(rel, local int) string {
		if ts[rel].tab != nil && local >= 0 && local < len(ts[rel].tab.Columns) {
			return ts[rel].tab.Columns[local].Name
		}
		if local >= 0 && local < len(ts[rel].names) {
			return ts[rel].names[local]
		}
		return ""
	}
	type constraint struct {
		vals []Value
		in   bool
	}
	constraints := func(rel, local int) (constraint, bool) {
		var out constraint
		consider := func(e qexpr) {
			for _, term := range andTerms(e) {
				switch x := term.(type) {
				case *qbin:
					if x.op != "=" && x.op != "==" {
						continue
					}
					var c *qcol
					var v Value
					okValue := false
					if lc, ok := x.left.(*qcol); ok && !hasColumnRef(x.right) {
						c = lc
						v, okValue = constantValue(x.right)
					} else if rc, ok := x.right.(*qcol); ok && !hasColumnRef(x.left) {
						c = rc
						v, okValue = constantValue(x.left)
					}
					if c == nil || !okValue || c.idx != ts[rel].offset+local {
						continue
					}
					out.vals = append(out.vals, v)
				case *inExpr:
					if x.not {
						continue
					}
					c, ok := x.left.(*qcol)
					if !ok || c.idx != ts[rel].offset+local {
						continue
					}
					vals := make([]Value, 0, len(x.list))
					okList := true
					for _, item := range x.list {
						v, ok := constantValue(item)
						if !ok {
							okList = false
							break
						}
						vals = append(vals, v)
					}
					if !okList {
						continue
					}
					out.vals = append(out.vals, vals...)
					out.in = true
				}
			}
		}
		for i := range q.from {
			consider(q.from[i].on)
		}
		consider(sourceWhere)
		return out, len(out.vals) > 0
	}
	add := func(dstRel, dstLocal int, src constraint) {
		if dstLocal < 0 || len(src.vals) == 0 {
			return
		}
		name := colName(dstRel, dstLocal)
		if name == "" {
			return
		}
		alias := ts[dstRel].alias
		if alias == "" && ts[dstRel].tab != nil {
			alias = ts[dstRel].tab.Name
		}
		left := &qcol{table: alias, name: name, idx: -2}
		if src.in {
			list := make([]qexpr, len(src.vals))
			for i, v := range src.vals {
				list[i] = &qlit{v: v}
			}
			q.where = andExpr(q.where, &inExpr{left: left, list: list})
			return
		}
		for _, v := range src.vals {
			q.where = andExpr(q.where, &qbin{op: "=", left: left, right: &qlit{v: v}})
		}
	}
	joinTerms := andTerms(sourceWhere)
	for i := range q.from {
		joinTerms = append(joinTerms, andTerms(q.from[i].on)...)
	}
	for _, term := range joinTerms {
		b, ok := term.(*qbin)
		if !ok || (b.op != "=" && b.op != "==") {
			continue
		}
		l, lok := b.left.(*qcol)
		r, rok := b.right.(*qcol)
		if !lok || !rok {
			continue
		}
		lr, rr := -1, -1
		for i := 0; i < limit; i++ {
			if _, ok := localCol(i, l.idx); ok {
				lr = i
			}
			if _, ok := localCol(i, r.idx); ok {
				rr = i
			}
		}
		if lr < 0 || rr < 0 || lr == rr {
			continue
		}
		ll, _ := localCol(lr, l.idx)
		rl, _ := localCol(rr, r.idx)
		if c, ok := constraints(lr, ll); ok {
			add(rr, rl, c)
		}
		if c, ok := constraints(rr, rl); ok {
			add(lr, ll, c)
		}
	}
}

func estimateFilteredRows(q *selectQuery, ts []joinTable, ri int, base int64, stats map[string]*indexStat, indexes []*Index) int64 {
	tab := ts[ri].tab
	if tab == nil {
		return base
	}
	jt := ts[ri]
	width := len(tab.Columns)
	localCol := func(c *qcol) (int, bool) {
		if c == nil || c.idx < jt.offset || c.idx >= jt.offset+width {
			return 0, false
		}
		ci := c.idx - jt.offset
		if ci < 0 || ci >= len(tab.Columns) {
			return 0, false
		}
		return ci, true
	}
	indexEstimate := func(ci int) (int64, bool) {
		for _, idx := range indexes {
			if idx.Partial || idx.HasExpr {
				continue
			}
			if err := idx.resolve(tab); err != nil || len(idx.cols) == 0 || idx.cols[0] != ci {
				continue
			}
			st := stats[foldName(idx.Name)]
			if st == nil || len(st.avg) == 0 || st.avg[0] <= 0 {
				continue
			}
			return st.avg[0], true
		}
		return 0, false
	}
	terms := andTerms(q.where)
	if ri < len(q.from) {
		terms = append(terms, andTerms(q.from[ri].on)...)
	}
	best := base
	lo, hi := map[int]bool{}, map[int]bool{}
	for _, term := range terms {
		switch x := term.(type) {
		case *qbetween:
			c, ok := x.left.(*qcol)
			if !ok {
				continue
			}
			if _, ok := localCol(c); !ok {
				continue
			}
			lo[c.idx], hi[c.idx] = true, true
		case *inExpr:
			c, ok := x.left.(*qcol)
			if !ok || x.not {
				continue
			}
			ci, ok := localCol(c)
			if !ok {
				continue
			}
			est := base / 10
			if iv, ok := indexEstimate(ci); ok {
				est = iv * int64(len(x.list))
			}
			if est < 1 {
				est = 1
			}
			if est < best {
				best = est
			}
		case *qbin:
			c, ok := x.left.(*qcol)
			if !ok || hasColumnRef(x.right) {
				continue
			}
			ci, ok := localCol(c)
			if !ok {
				continue
			}
			switch x.op {
			case "=", "==":
				est := base / 10
				if iv, ok := indexEstimate(ci); ok {
					est = iv
				}
				if est < 1 {
					est = 1
				}
				if est < best {
					best = est
				}
			case ">", ">=":
				lo[c.idx] = true
			case "<", "<=":
				hi[c.idx] = true
			}
		}
	}
	for c := range lo {
		est := base / 4
		if hi[c] {
			est = base / 16
		}
		if est < 1 {
			est = 1
		}
		if est < best {
			best = est
		}
	}
	for c := range hi {
		if lo[c] {
			continue
		}
		est := base / 4
		if est < 1 {
			est = 1
		}
		if est < best {
			best = est
		}
	}
	if best < 1 {
		best = 1
	}
	return best
}

// joinCostOrder estimates the two-table nested-loop cost in both directions.
// A relation with a selective filter is not always the best outer relation:
// the other side's join index or rowid determines the per-row cost.
func (db *DB) joinCostOrder(q *selectQuery, ts []joinTable, filtered []int64, counts map[string]int64, stats map[string]*indexStat, indexesByTable map[string][]*Index) []int {
	if len(ts) != 2 {
		return nil
	}
	filtered = append([]int64(nil), filtered...)
	type joinCol struct {
		rel  int
		col  int
		name string
	}
	var pairs [][2]joinCol
	collect := func(e qexpr) {
		for _, term := range andTerms(e) {
			b, ok := term.(*qbin)
			if !ok || (b.op != "=" && b.op != "==") {
				continue
			}
			l, lok := b.left.(*qcol)
			r, rok := b.right.(*qcol)
			if !lok || !rok {
				continue
			}
			rel := func(c *qcol) int {
				for i := range ts {
					w := 0
					if ts[i].tab != nil {
						w = len(ts[i].tab.Columns)
					} else {
						w = len(ts[i].names)
					}
					if c.idx >= ts[i].offset && c.idx < ts[i].offset+w {
						return i
					}
				}
				return -1
			}
			lr, rr := rel(l), rel(r)
			if lr < 0 || rr < 0 || lr == rr {
				continue
			}
			pairs = append(pairs, [2]joinCol{{rel: lr, col: l.idx - ts[lr].offset, name: l.name}, {rel: rr, col: r.idx - ts[rr].offset, name: r.name}})
		}
	}
	for i := range q.from {
		collect(q.from[i].on)
	}
	collect(q.where)
	if len(pairs) == 0 {
		return nil
	}
	fanout := func(rel int, jc joinCol) int64 {
		tab := ts[rel].tab
		if tab == nil {
			return 1
		}
		if jc.col == tab.RowidAlias || jc.col >= len(tab.Columns) && isRowidName(jc.name) {
			return 1
		}
		if jc.col >= 0 && jc.col < len(tab.Columns) {
			for _, idx := range indexesByTable[foldName(tab.Name)] {
				if idx == nil || !idx.Supported || idx.HasExpr || idx.Partial {
					continue
				}
				if err := idx.resolve(tab); err != nil || len(idx.cols) == 0 || idx.cols[0] != jc.col {
					continue
				}
				st := stats[foldName(idx.Name)]
				if st != nil && len(st.avg) > 0 && st.avg[0] > 0 {
					return st.avg[0]
				}
			}
		}
		if n := counts[foldName(tab.Name)]; n > 0 {
			return n
		}
		return 1
	}
	constraintCount := func(rel int, jc joinCol) (int64, bool) {
		best := int64(0)
		found := false
		consider := func(e qexpr) {
			for _, term := range andTerms(e) {
				switch x := term.(type) {
				case *qbin:
					if x.op != "=" && x.op != "==" {
						continue
					}
					c, ok := x.left.(*qcol)
					if !ok || hasColumnRef(x.right) {
						continue
					}
					if c.idx == ts[rel].offset+jc.col {
						found = true
						best = 1
					}
				case *inExpr:
					if x.not {
						continue
					}
					c, ok := x.left.(*qcol)
					if !ok {
						continue
					}
					if c.idx == ts[rel].offset+jc.col {
						n := int64(len(x.list))
						if !found || n < best {
							best = n
						}
						found = true
					}
				}
			}
		}
		for i := range q.from {
			consider(q.from[i].on)
		}
		consider(q.where)
		return best, found
	}
	cost := [2]int64{}
	for outer := 0; outer < 2; outer++ {
		inner := 1 - outer
		bestFanout := int64(0)
		var outerJoin joinCol
		for _, pair := range pairs {
			var innerJoin joinCol
			if pair[0].rel == inner {
				innerJoin = pair[0]
				outerJoin = pair[1]
			} else if pair[1].rel == inner {
				innerJoin = pair[1]
				outerJoin = pair[0]
			} else {
				continue
			}
			f := fanout(inner, innerJoin)
			if bestFanout == 0 || f < bestFanout {
				bestFanout = f
			}
			if n, ok := constraintCount(inner, innerJoin); ok {
				outerTab := ts[outer].tab
				est := int64(0)
				if outerJoin.col == outerTab.RowidAlias || outerJoin.col >= len(outerTab.Columns) && isRowidName(outerJoin.name) {
					est = n
				} else if outerJoin.col >= 0 && outerJoin.col < len(outerTab.Columns) {
					est = n
					for _, idx := range indexesByTable[foldName(outerTab.Name)] {
						if idx == nil || !idx.Supported || idx.HasExpr || idx.Partial {
							continue
						}
						if err := idx.resolve(outerTab); err != nil || len(idx.cols) == 0 || idx.cols[0] != outerJoin.col {
							continue
						}
						if st := stats[foldName(idx.Name)]; st != nil && len(st.avg) > 0 && st.avg[0] > 0 {
							est = n * st.avg[0]
						}
						break
					}
				}
				if est > 0 && est < filtered[outer] {
					filtered[outer] = est
				}
			}
		}
		if bestFanout == 0 {
			bestFanout = counts[foldName(ts[inner].tab.Name)]
			if bestFanout < 1 {
				bestFanout = 1
			}
		}
		rows := filtered[outer]
		if rows < 1 {
			rows = 1
		}
		cost[outer] = rows * bestFanout
		if cost[outer] < 0 {
			cost[outer] = int64(^uint64(0) >> 1)
		}
	}
	if cost[0] < cost[1] {
		return []int{0, 1}
	}
	if cost[1] < cost[0] {
		return []int{1, 0}
	}
	if filtered[0] <= filtered[1] {
		return []int{0, 1}
	}
	return []int{1, 0}
}

func resetColumnIdxs(e qexpr) {
	walkExpr(e, func(n qexpr) {
		if c, ok := n.(*qcol); ok && c.idx >= 0 {
			c.idx = -2
		}
	})
}

func orderPos(order []int, old int) int {
	for i, v := range order {
		if v == old {
			return i
		}
	}
	return -1
}

func andExpr(a, b qexpr) qexpr {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &qbin{op: "AND", left: a, right: b}
}

// rowidChainOrder returns an order for a three-table inner join whose rowid
// equalities form one chain. C SQLite drives the chain from the end that is
// referenced by the others, so each following relation is a rowid probe.
// rowidStarOrder handles the rowid tree shape with one centre and leaves.
// C scans a leaf and then probes the centre and the remaining leaves, or scans
// the centre first when the rowid edges point outward.
func rowidStarOrder(ts []joinTable, in, out []int, indexedLiteral, plainLiteral []bool, usePlain bool) []int {
	center := -1
	for i := range ts {
		degree := in[i] + out[i]
		if degree > 1 {
			if center >= 0 {
				return nil
			}
			center = i
		} else if degree == 0 {
			return nil
		}
	}
	if center < 0 {
		return nil
	}
	centerIn, centerOut := in[center], out[center]
	if centerIn > 0 && centerOut > 0 {
		return nil
	}
	preferred := -1
	for i := range ts {
		if i == center {
			continue
		}
		if indexedLiteral[i] {
			if preferred >= 0 {
				return nil
			}
			preferred = i
		}
	}
	if preferred < 0 {
		for i := range ts {
			if i == center {
				continue
			}
			if plainLiteral[i] {
				preferred = i
				break
			}
		}
	}
	if centerOut > 0 {
		// The centre is the non-rowid side; scan it first and probe the leaves.
		order := []int{center}
		for i := range ts {
			if i != center {
				order = append(order, i)
			}
		}
		return order
	}
	if preferred < 0 {
		preferred = 0
		if preferred == center {
			preferred = 1
		}
	}
	order := []int{preferred, center}
	for i := range ts {
		if i != center && i != preferred {
			order = append(order, i)
		}
	}
	return order
}

func (db *DB) rowidChainOrder(q *selectQuery, ts []joinTable, usePlain bool) []int {
	width := func(i int) int {
		if ts[i].tab != nil {
			return len(ts[i].tab.Columns)
		}
		return len(ts[i].names)
	}
	relation := func(idx int) int {
		for i := range ts {
			if idx >= ts[i].offset && idx < ts[i].offset+width(i) {
				return i
			}
		}
		return -1
	}
	rowidColumn := func(rel int, c *qcol) bool {
		if rel < 0 || ts[rel].tab == nil {
			return false
		}
		col := c.idx - ts[rel].offset
		if ts[rel].tab.RowidAlias >= 0 && col == ts[rel].tab.RowidAlias {
			return true
		}
		return col >= len(ts[rel].tab.Columns) && isRowidName(c.name)
	}
	type edge struct{ from, to int }
	var edges []edge
	indexed := make(map[[2]int]bool)
	indexes, _ := db.indexes()
	for rel := range ts {
		if ts[rel].tab == nil {
			continue
		}
		for _, idx := range indexes {
			if idx == nil || !idx.Supported || foldName(idx.Table) != foldName(ts[rel].tab.Name) {
				continue
			}
			if err := idx.resolve(ts[rel].tab); err != nil || len(idx.cols) == 0 {
				continue
			}
			indexed[[2]int{rel, idx.cols[0]}] = true
		}
	}
	indexedLiteral := make([]bool, len(ts))
	plainLiteral := make([]bool, len(ts))
	collect := func(e qexpr) {
		for _, term := range andTerms(e) {
			b, ok := term.(*qbin)
			if !ok {
				continue
			}
			l, lok := b.left.(*qcol)
			r, rok := b.right.(*qcol)
			if b.op == "=" || b.op == "==" {
				if lok && rok {
					lr, rr := relation(l.idx), relation(r.idx)
					if lr < 0 || rr < 0 || lr == rr {
						continue
					}
					switch {
					case rowidColumn(lr, l) && !rowidColumn(rr, r):
						edges = append(edges, edge{from: rr, to: lr})
					case rowidColumn(rr, r) && !rowidColumn(lr, l):
						edges = append(edges, edge{from: lr, to: rr})
					}
					continue
				}
			}
			var c *qcol
			switch {
			case lok && !hasColumnRef(b.right):
				c = l
			case rok && !hasColumnRef(b.left):
				c = r
			default:
				continue
			}
			rel := relation(c.idx)
			if rel < 0 || rowidColumn(rel, c) {
				continue
			}
			if indexed[[2]int{rel, c.idx - ts[rel].offset}] {
				indexedLiteral[rel] = true
			} else {
				plainLiteral[rel] = true
			}
		}
	}
	for i := range q.from {
		collect(q.from[i].on)
	}
	collect(q.where)
	if len(edges) != len(ts)-1 {
		return nil
	}
	out := make([]int, len(ts))
	in := make([]int, len(ts))
	for _, e := range edges {
		out[e.from]++
		in[e.to]++
	}
	source, sink := -1, -1
	sources, sinks := 0, 0
	for i := range ts {
		if in[i] == 0 {
			sources++
			source = i
		}
		if out[i] == 0 {
			sinks++
			sink = i
		}
	}
	if sources > 1 || sinks > 1 {
		return rowidStarOrder(ts, in, out, indexedLiteral, plainLiteral, usePlain)
	}
	if source < 0 || sink < 0 {
		return nil
	}
	start := -1
	mode := 0 // 0 follows edges forward, 1 backward, 2 tries both
	indexedStart := -1
	for i := range ts {
		if indexedLiteral[i] {
			if indexedStart >= 0 {
				return nil
			}
			indexedStart = i
		}
	}
	plainStart := -1
	for i := range ts {
		if !usePlain || !plainLiteral[i] {
			continue
		}
		if plainStart >= 0 {
			return nil
		}
		switch i {
		case source:
			plainStart = i
		case sink:
			plainStart = i
		default:
			plainStart = i
		}
	}
	if indexedStart >= 0 {
		if plainStart >= 0 {
			return nil
		}
		start = indexedStart
		if indexedStart == source {
			mode = 0
		} else if indexedStart == sink {
			mode = 1
		} else {
			mode = 2
		}
	} else if plainStart >= 0 {
		start = plainStart
		if plainStart == source {
			mode = 0
		} else if plainStart == sink {
			mode = 1
		} else {
			mode = 2
		}
	} else {
		start = source
	}
	order := []int{start}
	used := map[int]bool{start: true}
	for len(order) < len(ts) {
		forward, backward := -1, -1
		for _, e := range edges {
			if used[e.from] && !used[e.to] {
				if forward >= 0 {
					return nil
				}
				forward = e.to
			}
			if used[e.to] && !used[e.from] {
				if backward >= 0 {
					return nil
				}
				backward = e.from
			}
		}
		next := -1
		switch mode {
		case 0:
			next = forward
		case 1:
			next = backward
		default:
			if backward >= 0 {
				next = backward
			} else {
				next = forward
			}
		}
		if next < 0 {
			return nil
		}
		order = append(order, next)
		used[next] = true
	}
	return order
}
