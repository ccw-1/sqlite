package sqlite

import (
	"fmt"
	"sort"
)

func (db *DB) queryWindowGrouped(q *selectQuery, tab *Table, ts []joinTable) (*Rows, error) {
	return db.queryWindowGroupedScan(q, tab, ts, db.scanTable)
}

// queryWindowGroupedScan runs a grouped window query over a caller supplied
// scan.
func (db *DB) queryWindowGroupedScan(q *selectQuery, tab *Table, ts []joinTable, scan scanFunc) (*Rows, error) {
	var corrEval func([]Value) ([]Value, error)
	if len(q.corr) > 0 {
		corrEval = func(vals []Value) ([]Value, error) { return db.evalCorr(q.corr, ts, vals) }
	}
	b := newGroupBuilder(q, db, corrEval)
	if err := scan(tab, func(rowid int64, vals []Value) error {
		if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) {
			vals = append([]Value(nil), vals...)
			vals[tab.RowidAlias] = Int(rowid)
		}
		if q.where != nil {
			ok, err := q.where.eval(rowid, vals)
			if err != nil {
				return err
			}
			if !truth(ok) {
				return nil
			}
		}
		return b.add(groupRow{rowid: rowid, vals: vals})
	}); err != nil {
		return nil, err
	}
	groups, err := b.finishGroups()
	if err != nil {
		return nil, err
	}
	if q.having != nil {
		kept := groups[:0]
		for _, g := range groups {
			v, err := evalGroupExpr(q.having, g)
			if err != nil {
				return nil, err
			}
			if truth(v) {
				kept = append(kept, g)
			}
		}
		groups = kept
	}
	baseLen := 0
	if len(groups) > 0 && groups[0].first != nil {
		baseLen = len(groups[0].first.vals)
	}
	slots := make(map[*aggExpr]int, len(b.specs))
	for i, s := range b.specs {
		slots[s] = baseLen + i
	}
	rows := make([]windowRow, 0, len(groups))
	for _, g := range groups {
		vals := make([]Value, baseLen+len(b.specs))
		if g.first != nil {
			copy(vals, g.first.vals)
		}
		for i, s := range b.specs {
			vals[baseLen+i] = g.agg[s]
		}
		rows = append(rows, windowRow{vals: vals})
	}
	winVals := make(map[*windowExpr][]Value)
	for _, it := range q.items {
		we, ok := it.expr.(*windowExpr)
		if !ok {
			continue
		}
		replaceAggs(we, slots)
		vals, err := evalWindow(we, rows)
		if err != nil {
			return nil, err
		}
		winVals[we] = vals
	}
	for _, o := range q.order {
		if we, ok := o.expr.(*windowExpr); ok {
			if _, ok := winVals[we]; ok {
				continue
			}
			replaceAggs(we, slots)
			vals, err := evalWindow(we, rows)
			if err != nil {
				return nil, err
			}
			winVals[we] = vals
		}
	}
	cols := make([]string, len(q.items))
	for i, it := range q.items {
		cols[i] = selectColumnName(q, it)
	}
	data := make([][]Value, 0, len(groups))
	for gi, g := range groups {
		vals := make([]Value, len(q.items))
		for i, it := range q.items {
			if we, ok := it.expr.(*windowExpr); ok {
				vals[i] = winVals[we][gi]
			} else {
				v, err := evalGroupExpr(it.expr, g)
				if err != nil {
					return nil, err
				}
				vals[i] = v
			}
		}
		data = append(data, vals)
	}
	if q.distinct {
		seen := make(map[string]bool, len(data))
		kept := data[:0]
		colls := selectCollations(q.items)
		for _, row := range data {
			k := dedupeKey(row, colls)
			if seen[k] {
				continue
			}
			seen[k] = true
			kept = append(kept, row)
		}
		data = kept
	}
	if len(q.order) > 0 {
		order := q.order
		sort.SliceStable(data, func(i, j int) bool {
			for _, o := range order {
				var a, b Value
				if we, ok := o.expr.(*windowExpr); ok {
					a, b = winVals[we][i], winVals[we][j]
				} else {
					a, _ = evalGroupExpr(o.expr, groups[i])
					b, _ = evalGroupExpr(o.expr, groups[j])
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
		for i, j := 0, len(data)-1; i < j; i, j = i+1, j-1 {
			data[i], data[j] = data[j], data[i]
		}
	}
	if q.offset > 0 {
		if q.offset >= len(data) {
			data = nil
		} else {
			data = data[q.offset:]
		}
	}
	if q.limit >= 0 && q.limit < len(data) {
		data = data[:q.limit]
	}
	return &Rows{cols: cols, data: data}, nil
}

func replaceAggs(e qexpr, slots map[*aggExpr]int) qexpr {
	if a, ok := e.(*aggExpr); ok {
		if idx, ok := slots[a]; ok {
			return &qcol{idx: idx}
		}
		return e
	}
	mapChildren(e, func(c qexpr) qexpr { return replaceAggs(c, slots) })
	return e
}

var _ = fmt.Sprintf
