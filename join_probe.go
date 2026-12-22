package sqlite

import "strings"

type joinProbeSpec struct {
	idx      *Index
	rowid    bool
	outerIdx int
}

// findJoinProbe finds an equality in the ON clause of the current join level
// where one side is a column of the current table and the other side comes
// from an earlier table, and an index starts with the current column.
func (db *DB) findJoinProbe(ts []joinTable, level int, on, where qexpr, hint string, notIndexed bool) (*joinProbeSpec, error) {
	if level <= 0 || level >= len(ts) || notIndexed || on == nil && where == nil {
		return nil, nil
	}
	jt := &ts[level]
	if jt.tab == nil || jt.tab.RootPage == 0 {
		return nil, nil
	}
	indexes, err := db.indexes()
	if err != nil {
		return nil, err
	}
	terms := andTerms(on)
	// An equality in WHERE between the current table and an earlier one is a
	// join constraint too; the WHERE is re-checked, so a probe only narrows.
	if where != nil {
		terms = append(terms, andTerms(where)...)
	}
	for _, term := range terms {
		b, ok := term.(*qbin)
		if !ok || b.op != "=" && b.op != "==" {
			continue
		}
		l, lok := b.left.(*qcol)
		r, rok := b.right.(*qcol)
		if !lok || !rok {
			continue
		}
		cur, outer := pickProbeSides(l, r, jt)
		if cur == nil || outer == nil {
			continue
		}
		col := cur.idx - jt.offset
		// A join on the rowid (the INTEGER PRIMARY KEY alias or a rowid
		// pseudo column) seeks the table b-tree directly.
		if hint == "" && col >= 0 {
			if jt.tab.RowidAlias >= 0 && col == jt.tab.RowidAlias ||
				col >= len(jt.tab.Columns) && isRowidName(cur.name) {
				return &joinProbeSpec{rowid: true, outerIdx: outer.idx}, nil
			}
		}
		for _, idx := range indexes {
			if !idx.Supported || foldName(idx.Table) != foldName(jt.tab.Name) {
				continue
			}
			if hint != "" && !strings.EqualFold(idx.Name, hint) {
				continue
			}
			if err := idx.resolve(jt.tab); err != nil || idx.HasExpr || idx.Partial || len(idx.cols) == 0 {
				continue
			}
			if idx.cols[0] == col {
				return &joinProbeSpec{idx: idx, outerIdx: outer.idx}, nil
			}
		}
	}
	return nil, nil
}

// probeCoversOn reports whether the probe already enforces the whole ON clause,
// in which case the executor can skip evaluating it. It only accepts a single
// equality whose inner side is the probed column, which is what findJoinProbe
// consumed.
func probeCoversOn(jt *joinTable, on qexpr, p *joinProbeSpec) bool {
	if p == nil || on == nil {
		return false
	}
	terms := andTerms(on)
	if len(terms) != 1 {
		return false
	}
	b, ok := terms[0].(*qbin)
	if !ok || b.op != "=" && b.op != "==" {
		return false
	}
	l, lok := b.left.(*qcol)
	r, rok := b.right.(*qcol)
	if !lok || !rok {
		return false
	}
	cur, outer := pickProbeSides(l, r, jt)
	if cur == nil || outer == nil {
		return false
	}
	col := cur.idx - jt.offset
	if p.rowid {
		if col < 0 {
			return false
		}
		return jt.tab != nil && (jt.tab.RowidAlias >= 0 && col == jt.tab.RowidAlias || col >= len(jt.tab.Columns) && isRowidName(cur.name))
	}
	return p.idx != nil && len(p.idx.cols) > 0 && p.idx.cols[0] == col
}

func pickProbeSides(a, b *qcol, jt *joinTable) (cur, outer *qcol) {
	width := 0
	if jt.tab != nil {
		width = len(jt.tab.Columns)
	} else {
		width = len(jt.names)
	}
	inCur := func(c *qcol) bool { return c.idx >= jt.offset && c.idx < jt.offset+width }
	inOuter := func(c *qcol) bool { return c.idx >= 0 && c.idx < jt.offset }
	switch {
	case inCur(a) && inOuter(b):
		return a, b
	case inCur(b) && inOuter(a):
		return b, a
	}
	return nil, nil
}

func (p *joinProbeSpec) outerValue(flat []Value) (Value, error) {
	if p.outerIdx < 0 || p.outerIdx >= len(flat) {
		return Null(), nil
	}
	return flat[p.outerIdx], nil
}

// rowidProbeValue converts an outer value to a rowid for a rowid seek. SQLite
// applies numeric affinity, so an integral real or numeric text matches too.
func rowidProbeValue(v Value) (int64, bool) {
	switch v.Kind {
	case KindInt:
		return v.Int, true
	case KindFloat:
		if v.Float == float64(int64(v.Float)) && v.Float >= -9.2233720368547758e18 && v.Float <= 9.2233720368547758e18 {
			return int64(v.Float), true
		}
	case KindText:
		if n, ok := affinityInteger(string(v.Bytes)); ok {
			return n, true
		}
	}
	return 0, false
}
