package sqlite

import "io"

func buildSkipPlan(idx *Index, eq []Value, hasEq []bool) *indexPlan {
	for k := 1; k < len(idx.cols); k++ {
		if !hasEq[k] {
			continue
		}
		sp := &indexPlan{idx: idx, rangeCol: -1, skip: k}
		for j := k; j < len(idx.cols) && hasEq[j]; j++ {
			sp.skipEq = append(sp.skipEq, eq[j])
		}
		return sp
	}
	return nil
}

func indexSkipEstimate(p *indexPlan, st *indexStat) int64 {
	if st == nil || st.rows <= 0 {
		return -1
	}
	est := st.rows
	if p.skip < len(st.avg) && st.avg[p.skip] > 1 {
		est /= st.avg[p.skip]
	}
	if est < 1 {
		est = 1
	}
	return est
}

func (db *DB) distinctIndexPrefixes(idx *Index, n int) ([][]Value, error) {
	cur, err := db.NewIndexCursorForIndex(idx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var out [][]Value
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
		if len(vals) < n+1 {
			continue
		}
		k := string(encodeRecord(vals[:n]))
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, append([]Value(nil), vals[:n]...))
	}
	return out, nil
}

func (db *DB) scanSkipIndexPlan(q *selectQuery, tab *Table, plan *indexPlan) ([]indexRow, error) {
	prefixes, err := db.distinctIndexPrefixes(plan.idx, plan.skip)
	if err != nil {
		return nil, err
	}
	var rows []indexRow
	for _, pre := range prefixes {
		seek := append(append([]Value(nil), pre...), plan.skipEq...)
		cur, err := db.NewIndexCursorForIndex(plan.idx)
		if err != nil {
			return nil, err
		}
		if err := cur.SeekPrefix(seek); err != nil {
			return nil, err
		}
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
			if len(vals) < len(seek)+1 {
				break
			}
			match := true
			for i := range pre {
				if compareIndexValue(vals[i], pre[i], collAt(plan.idx.Collations, i)) != 0 {
					match = false
					break
				}
			}
			if !match {
				break
			}
			for i, want := range plan.skipEq {
				pos := plan.skip + i
				if compareIndexValue(vals[pos], want, collAt(plan.idx.Collations, pos)) != 0 {
					match = false
					break
				}
			}
			if !match {
				break
			}
			if plan.withoutRowid {
				if len(vals) < len(plan.idx.cols)+len(tab.PKOrder) {
					return nil, corruptf("index entry has no primary key")
				}
				var tabVals []Value
				if plan.cover {
					tabVals = withoutRowidCoverValues(tab, plan.idx, vals)
				} else {
					key := vals[len(plan.idx.cols) : len(plan.idx.cols)+len(tab.PKOrder)]
					var exists bool
					tabVals, exists, err = db.getWithoutRowidRow(tab, key)
					if err != nil {
						return nil, err
					}
					if !exists {
						continue
					}
				}
				if q.where != nil {
					ok, err := q.where.eval(0, tabVals)
					if err != nil {
						return nil, err
					}
					if !truth(ok) {
						continue
					}
				}
				rows = append(rows, indexRow{vals: tabVals})
				continue
			}
			rowid := vals[len(vals)-1]
			if rowid.Kind != KindInt {
				return nil, corruptf("index entry has no rowid")
			}
			var tabVals []Value
			if plan.cover {
				tabVals = make([]Value, len(tab.Columns))
				for i := range tabVals {
					tabVals[i] = Null()
				}
				for i, c := range plan.idx.cols {
					if i < len(vals)-1 && c >= 0 && c < len(tabVals) {
						tabVals[c] = vals[i]
					}
				}
			} else {
				var exists bool
				tabVals, exists, err = db.getRow(tab, rowid.Int)
				if err != nil {
					return nil, err
				}
				if !exists {
					continue
				}
			}
			if tab.RowidAlias >= 0 && tab.RowidAlias < len(tabVals) {
				tabVals = append([]Value(nil), tabVals...)
				tabVals[tab.RowidAlias] = Int(rowid.Int)
			}
			if q.where != nil {
				ok, err := q.where.eval(rowid.Int, tabVals)
				if err != nil {
					return nil, err
				}
				if !truth(ok) {
					continue
				}
			}
			rows = append(rows, indexRow{rowid: rowid.Int, vals: tabVals})
		}
	}
	return rows, nil
}
