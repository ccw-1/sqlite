package sqlite

import "io"

func (db *DB) queryIntersect(q *selectQuery, tab *Table, plans []*indexPlan) (*Rows, error) {
	sets := make([]map[int64]struct{}, len(plans))
	for i, p := range plans {
		set, err := db.collectIndexRowids(p)
		if err != nil {
			return nil, err
		}
		sets[i] = set
	}
	small := 0
	for i := 1; i < len(sets); i++ {
		if len(sets[i]) < len(sets[small]) {
			small = i
		}
	}
	type row struct {
		rowid int64
		vals  []Value
	}
	var rows []row
	for rowid := range sets[small] {
		ok := true
		for i, set := range sets {
			if i == small {
				continue
			}
			if _, exists := set[rowid]; !exists {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		tabVals, exists, err := db.getRow(tab, rowid)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		if tab.RowidAlias >= 0 && tab.RowidAlias < len(tabVals) {
			tabVals = append([]Value(nil), tabVals...)
			tabVals[tab.RowidAlias] = Int(rowid)
		}
		if q.where != nil {
			ok, err := q.where.eval(rowid, tabVals)
			if err != nil {
				return nil, err
			}
			if !truth(ok) {
				continue
			}
		}
		rows = append(rows, row{rowid: rowid, vals: tabVals})
	}
	return runQuery(q, tab, func(_ *Table, fn func(int64, []Value) error) error {
		for _, r := range rows {
			if err := fn(r.rowid, r.vals); err != nil {
				return err
			}
		}
		return nil
	})
}

func (db *DB) collectIndexRowids(plan *indexPlan) (map[int64]struct{}, error) {
	cur, err := db.NewIndexCursorForIndex(plan.idx)
	if err != nil {
		return nil, err
	}
	if len(plan.prefix) > 0 {
		if err := cur.SeekPrefix(plan.prefix); err != nil {
			return nil, err
		}
	}
	out := make(map[int64]struct{})
	for {
		payload, err := cur.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		vals, err := DecodeRecord(payload)
		if err != nil {
			return nil, err
		}
		ok := true
		for i, v := range plan.prefix {
			if i >= len(vals) || compareIndexValue(vals[i], v, collAt(plan.idx.Collations, i)) != 0 {
				ok = false
				break
			}
		}
		if !ok {
			break
		}
		rowid := vals[len(vals)-1]
		if rowid.Kind != KindInt {
			return nil, corruptf("index entry has no rowid")
		}
		out[rowid.Int] = struct{}{}
	}
	return out, nil
}
