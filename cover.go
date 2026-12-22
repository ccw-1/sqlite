package sqlite

// indexCoversQuery reports whether every column the query reads can be taken
// from the index entry alone. Expression indexes and indexes with an
// expression key are not used as covering indexes.
func indexCoversQuery(q *selectQuery, tab *Table, idx *Index) bool {
	if tab == nil || idx == nil || len(idx.cols) == 0 {
		return false
	}
	// A grouped or aggregated query is covered when every column its
	// expressions read sits in the index; the group and HAVING expressions are
	// checked below with the projection.
	if q.hasWindow() {
		return false
	}
	covered := make([]bool, len(tab.Columns))
	for _, c := range idx.cols {
		if c < 0 || c >= len(tab.Columns) {
			return false
		}
		covered[c] = true
	}
	if tab.WithoutRowid {
		for _, name := range tab.PKOrder {
			c := columnIndex(tab, name)
			if c < 0 || c >= len(covered) {
				return false
			}
			covered[c] = true
		}
	}
	ok := true
	check := func(e qexpr) {
		if !ok || e == nil {
			return
		}
		walkColumnExprs(e, func(c *qcol) {
			if !ok || c.idx < 0 {
				return
			}
			// An index entry ends with the rowid, so the rowid alias and the
			// rowid names cost nothing to read.
			if c.idx == tab.RowidAlias || isRowidName(c.name) {
				return
			}
			if c.idx >= len(covered) || !covered[c.idx] {
				ok = false
			}
		})
	}
	for _, it := range q.items {
		check(it.expr)
	}
	check(q.where)
	for _, e := range q.group {
		check(e)
	}
	check(q.having)
	for _, o := range q.order {
		check(o.expr)
	}
	return ok
}

func walkColumnExprs(e qexpr, fn func(*qcol)) {
	walkExpr(e, func(n qexpr) {
		if c, ok := n.(*qcol); ok {
			fn(c)
		}
	})
}

func withoutRowidCoverValues(tab *Table, idx *Index, key []Value) []Value {
	vals := make([]Value, len(tab.Columns))
	for i := range vals {
		vals[i] = Null()
	}
	for i, c := range idx.cols {
		if i < len(key) && c >= 0 && c < len(vals) {
			vals[c] = key[i]
		}
	}
	for i, name := range tab.PKOrder {
		pos := len(idx.cols) + i
		c := columnIndex(tab, name)
		if pos < len(key) && c >= 0 && c < len(vals) {
			vals[c] = key[pos]
		}
	}
	return vals
}
