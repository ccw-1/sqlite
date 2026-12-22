package sqlite

import "sort"

type outerJoinedRow struct {
	flat []Value
}

func (db *DB) queryJoinOuterGeneral(q *selectQuery, ts []joinTable) (*Rows, error) {
	current, err := db.outerJoinRows(q, ts)
	if err != nil {
		return nil, err
	}

	var all []outerJoinedRow
	var gb *groupBuilder
	if q.hasAggregate() || len(q.group) > 0 || q.having != nil {
		var corrEval func([]Value) ([]Value, error)
		if len(q.corr) > 0 {
			corrEval = func(vals []Value) ([]Value, error) { return db.evalCorr(q.corr, ts, vals) }
		}
		gb = newGroupBuilder(q, db, corrEval)
	}
	for _, flat := range current {
		flat = append([]Value(nil), flat...)
		if len(q.corr) > 0 {
			extra, err := db.evalCorr(q.corr, ts, flat)
			if err != nil {
				return nil, err
			}
			flat = append(flat, extra...)
		}
		if q.where != nil {
			ok, err := q.where.eval(0, flat)
			if err != nil {
				return nil, err
			}
			if !truth(ok) {
				continue
			}
		}
		if gb != nil {
			if err := gb.add(groupRow{vals: flat}); err != nil {
				return nil, err
			}
		} else {
			all = append(all, outerJoinedRow{flat: flat})
		}
	}
	if gb != nil {
		return gb.finish()
	}
	if q.count {
		var data [][]Value
		if q.offset == 0 && (q.limit < 0 || q.limit > 0) {
			data = [][]Value{{Int(int64(len(all)))}}
		}
		return &Rows{cols: []string{"count(*)"}, data: data}, nil
	}
	cols := make([]string, len(q.items))
	for i, it := range q.items {
		cols[i] = selectColumnName(q, it)
	}
	type projected struct {
		flat []Value
		vals []Value
	}
	var out []projected
	for _, r := range all {
		vals := make([]Value, len(q.items))
		for i, it := range q.items {
			v, err := it.expr.eval(0, r.flat)
			if err != nil {
				return nil, err
			}
			vals[i] = v
		}
		out = append(out, projected{flat: r.flat, vals: vals})
	}
	if q.distinct {
		seen := make(map[string]bool, len(out))
		kept := out[:0]
		colls := selectCollations(q.items)
		for _, p := range out {
			k := dedupeKey(p.vals, colls)
			if seen[k] {
				continue
			}
			seen[k] = true
			kept = append(kept, p)
		}
		out = kept
	}
	if len(q.order) > 0 {
		sort.SliceStable(out, func(i, j int) bool {
			for _, o := range q.order {
				a, err1 := o.expr.eval(0, out[i].flat)
				b, err2 := o.expr.eval(0, out[j].flat)
				if err1 != nil || err2 != nil {
					continue
				}
				c := compareOrderTerm(o, a, b)
				if c == 0 {
					continue
				}
				return c < 0
			}
			return false
		})
	}
	if q.reverse && len(q.order) == 0 {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	if q.offset > 0 {
		if q.offset >= len(out) {
			out = nil
		} else {
			out = out[q.offset:]
		}
	}
	if q.limit >= 0 && q.limit < len(out) {
		out = out[:q.limit]
	}
	data := make([][]Value, len(out))
	for i, p := range out {
		data[i] = p.vals
	}
	return &Rows{cols: cols, data: data}, nil
}

func (db *DB) outerJoinRows(q *selectQuery, ts []joinTable) ([][]Value, error) {
	leftRows, err := db.outerRelationRows(&ts[0])
	if err != nil {
		return nil, err
	}
	current := make([][]Value, len(leftRows))
	for i := range leftRows {
		current[i] = append([]Value(nil), leftRows[i]...)
	}
	for level := 1; level < len(ts); level++ {
		rightRows, err := db.outerRelationRows(&ts[level])
		if err != nil {
			return nil, err
		}
		rightWidth := 0
		if ts[level].tab != nil {
			rightWidth = len(ts[level].tab.Columns)
		} else {
			rightWidth = len(ts[level].names)
		}
		rightWidth += len(ts[level].extra)
		leftMatched := make([]bool, len(current))
		rightMatched := make([]bool, len(rightRows))
		var next [][]Value
		for li, lv := range current {
			for ri, rv := range rightRows {
				flat := append(append([]Value(nil), lv...), rv...)
				if q.from[level].on != nil {
					ok, err := q.from[level].on.eval(0, flat)
					if err != nil {
						return nil, err
					}
					if !truth(ok) {
						continue
					}
				}
				leftMatched[li] = true
				rightMatched[ri] = true
				next = append(next, flat)
			}
		}
		if q.from[level].left || q.from[level].full {
			for li, lv := range current {
				if leftMatched[li] {
					continue
				}
				flat := append([]Value(nil), lv...)
				for i := 0; i < rightWidth; i++ {
					flat = append(flat, Null())
				}
				next = append(next, flat)
			}
		}
		if q.from[level].right || q.from[level].full {
			for ri, rv := range rightRows {
				if rightMatched[ri] {
					continue
				}
				flat := make([]Value, 0, ts[level].offset+len(rv))
				for i := 0; i < ts[level].offset; i++ {
					flat = append(flat, Null())
				}
				flat = append(flat, rv...)
				next = append(next, flat)
			}
		}
		current = next
	}
	return current, nil
}

func (db *DB) outerRelationRows(jt *joinTable) ([][]Value, error) {
	if jt.tab == nil {
		if jt.rowidExtra > 0 {
			rows := make([][]Value, len(jt.rows))
			for i, vals := range jt.rows {
				rows[i] = plainJoinVals(jt, vals)
			}
			return rows, nil
		}
		return jt.rows, nil
	}
	var rows [][]Value
	err := db.scanTable(jt.tab, func(rowid int64, vals []Value) error {
		vals = append([]Value(nil), vals...)
		if jt.tab.RowidAlias >= 0 && jt.tab.RowidAlias < len(vals) {
			vals[jt.tab.RowidAlias] = Int(rowid)
		}
		for _, extra := range jt.extra {
			vals = append(vals, Null())
			_ = extra
		}
		rows = append(rows, vals)
		return nil
	})
	return rows, err
}
