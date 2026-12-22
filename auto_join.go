package sqlite

type autoJoinIndex struct {
	col      int
	outerIdx int
	rows     map[string][][]Value
}

func (a *autoJoinIndex) build(db *DB, jt *joinTable) error {
	a.rows = make(map[string][][]Value)
	if jt.tab == nil {
		return nil
	}
	return db.scanTable(jt.tab, func(rowid int64, vals []Value) error {
		vals = append([]Value(nil), vals...)
		if jt.tab.RowidAlias >= 0 && jt.tab.RowidAlias < len(vals) {
			vals[jt.tab.RowidAlias] = Int(rowid)
		}
		if a.col < 0 || a.col >= len(vals) {
			return nil
		}
		k := groupKey([]Value{vals[a.col]})
		a.rows[k] = append(a.rows[k], vals)
		return nil
	})
}

func (a *autoJoinIndex) lookup(v Value) [][]Value {
	return a.rows[groupKey([]Value{v})]
}

func (a *autoJoinIndex) outerValue(flat []Value) (Value, error) {
	if a.outerIdx < 0 || a.outerIdx >= len(flat) {
		return Null(), nil
	}
	return flat[a.outerIdx], nil
}

func findAutoJoinKey(ts []joinTable, level int, on qexpr) *autoJoinIndex {
	if on == nil || level <= 0 || level >= len(ts) {
		return nil
	}
	jt := &ts[level]
	width := 0
	if jt.tab != nil {
		width = len(jt.tab.Columns)
	} else {
		width = len(jt.names)
	}
	for _, term := range andTerms(on) {
		b, ok := term.(*qbin)
		if !ok || (b.op != "=" && b.op != "==") {
			continue
		}
		l, lok := b.left.(*qcol)
		r, rok := b.right.(*qcol)
		if !lok || !rok {
			continue
		}
		inCur := func(c *qcol) bool { return c.idx >= jt.offset && c.idx < jt.offset+width }
		inOuter := func(c *qcol) bool { return c.idx >= 0 && c.idx < jt.offset }
		if inCur(l) && inOuter(r) {
			return &autoJoinIndex{col: l.idx - jt.offset, outerIdx: r.idx}
		}
		if inCur(r) && inOuter(l) {
			return &autoJoinIndex{col: r.idx - jt.offset, outerIdx: l.idx}
		}
	}
	return nil
}
