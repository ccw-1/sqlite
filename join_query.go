package sqlite

import (
	"fmt"
	"io"
	"sort"
)

func (db *DB) queryJoin(q *selectQuery, ts []joinTable) (*Rows, error) {
	if len(ts) > 2 && joinHasOuter(q.from) {
		return db.queryJoinOuterGeneral(q, ts)
	}
	db.prepareFTSAux(q, ts)
	for _, f := range q.from {
		if (f.right || f.full) && len(ts) != 2 {
			return nil, fmt.Errorf("%w: RIGHT/FULL JOIN with more than two relations", ErrUnsupported)
		}
	}
	type joined struct {
		flat []Value
	}
	var all []joined
	var gb *groupBuilder
	if q.hasAggregate() || len(q.group) > 0 || q.having != nil {
		var corrEval func([]Value) ([]Value, error)
		if len(q.corr) > 0 {
			corrEval = func(vals []Value) ([]Value, error) { return db.evalCorr(q.corr, ts, vals) }
		}
		gb = newGroupBuilder(q, db, corrEval)
	}
	var probes []*joinProbeSpec
	probes = make([]*joinProbeSpec, len(ts))
	var autos []*autoJoinIndex
	autos = make([]*autoJoinIndex, len(ts))
	for i := 1; i < len(ts); i++ {
		p, err := db.findJoinProbe(ts, i, q.from[i].on, q.where, q.from[i].indexedBy, q.from[i].notIndexed)
		if err != nil {
			return nil, err
		}
		probes[i] = p
		if p == nil && q.from[i].indexedBy == "" && !q.from[i].notIndexed && db.pragmaIntValue("automatic_index") != 0 {
			a := findAutoJoinKey(ts, i, q.from[i].on)
			if a == nil {
				a = findAutoJoinKey(ts, i, q.where)
			}
			if a != nil {
				if err := a.build(db, &ts[i]); err != nil {
					return nil, err
				}
				autos[i] = a
			}
		}
	}
	finish := func(flat []Value) error {
		if len(q.corr) > 0 {
			extra, err := db.evalCorr(q.corr, ts, flat)
			if err != nil {
				return err
			}
			flat = append(append([]Value(nil), flat...), extra...)
		}
		if q.where != nil {
			ok, err := q.where.eval(0, flat)
			if err != nil {
				return err
			}
			if !truth(ok) {
				return nil
			}
		}
		if gb != nil {
			return gb.add(groupRow{vals: flat})
		}
		all = append(all, joined{flat: flat})
		return nil
	}
	rightFull := len(ts) == 2 && (q.from[1].right || q.from[1].full)
	if rightFull && q.from[1].full {
		q.from[1].left = true
	}
	var rightRows [][]Value
	var rightMatched []bool
	if rightFull {
		jt := ts[1]
		if jt.tab == nil {
			for _, vals := range jt.rows {
				rightRows = append(rightRows, append([]Value(nil), plainJoinVals(&jt, vals)...))
			}
		} else {
			if err := db.scanTable(jt.tab, func(rowid int64, vals []Value) error {
				if jt.tab.RowidAlias >= 0 && jt.tab.RowidAlias < len(vals) {
					vals = append([]Value(nil), vals...)
					vals[jt.tab.RowidAlias] = Int(rowid)
				}
				rightRows = append(rightRows, append([]Value(nil), vals...))
				return nil
			}); err != nil {
				return nil, err
			}
		}
		rightMatched = make([]bool, len(rightRows))
	}
	// A probe that enforces the whole ON clause needs no ON evaluation per row.
	skipOn := make([]bool, len(ts))
	for i := 1; i < len(ts); i++ {
		if probes[i] != nil {
			skipOn[i] = probeCoversOn(&ts[i], q.from[i].on, probes[i])
		}
	}
	// A rowid probe reuses one table cursor per level, so a seek allocates
	// only the decoded row.
	seekCursors := make([]*TableCursor, len(ts))
	// When the statement only aggregates, the joined row is consumed as soon as
	// the builder sees it, so one buffer per level can be reused instead of a
	// fresh slice per joined row.
	var rowBufs [][]Value
	if gb != nil {
		rowBufs = make([][]Value, len(ts))
	}
	// The record of a probed row is decoded into a buffer too: the row is
	// copied into the joined row before the next probe.
	var decodeBuf []Value
	indexCursors := make([]*indexCursor, len(ts))
	var walk func(level int, flat []Value) error
	walk = func(level int, flat []Value) error {
		if level == len(ts) {
			return finish(flat)
		}
		jt := ts[level]
		matched := false
		emit := func(vals []Value) error {
			var row []Value
			if rowBufs != nil {
				buf := rowBufs[level]
				if cap(buf) < len(flat)+len(vals) {
					buf = make([]Value, 0, len(flat)+len(vals))
				}
				row = append(buf[:0], flat...)
				row = append(row, vals...)
				rowBufs[level] = row
			} else {
				row = make([]Value, len(flat)+len(vals))
				copy(row, flat)
				copy(row[len(flat):], vals)
			}
			if q.from[level].on != nil && !skipOn[level] {
				ok, err := q.from[level].on.eval(0, row)
				if err != nil {
					return err
				}
				if !truth(ok) {
					return nil
				}
			}
			matched = true
			return walk(level+1, row)
		}
		if rightFull && level == 1 {
			for ri, vals := range rightRows {
				row := append(append([]Value(nil), flat...), vals...)
				if q.from[level].on != nil {
					ok, err := q.from[level].on.eval(0, row)
					if err != nil {
						return err
					}
					if !truth(ok) {
						continue
					}
				}
				matched = true
				rightMatched[ri] = true
				if err := walk(level+1, row); err != nil {
					return err
				}
			}
		} else if jt.tab == nil {
			for _, vals := range jt.rows {
				out := vals
				if len(ts) > 1 {
					out = plainJoinVals(&jt, vals)
				}
				if err := emit(out); err != nil {
					return err
				}
			}
		} else if auto := autos[level]; auto != nil {
			outer, err := auto.outerValue(flat)
			if err != nil {
				return err
			}
			if outer.Kind != KindNull {
				for _, vals := range auto.lookup(outer) {
					if err := emit(vals); err != nil {
						return err
					}
				}
			}
		} else if probe := probes[level]; probe != nil {
			outer, err := probe.outerValue(flat)
			if err != nil {
				return err
			}
			if probe.rowid {
				if id, ok := rowidProbeValue(outer); ok {
					cur := seekCursors[level]
					if cur == nil {
						cur, err = db.NewTableCursor(jt.tab.RootPage)
						if err != nil {
							return err
						}
						seekCursors[level] = cur
					}
					if err := cur.SeekRowid(id); err != nil {
						return err
					}
					rid, payload, err := cur.Next()
					if err != nil && err != io.EOF {
						return err
					}
					if err == nil && rid == id {
						stored, derr := DecodeRecordInto(decodeBuf[:0], payload)
						if derr != nil {
							return derr
						}
						decodeBuf = stored
						tabVals, _, verr := rowValuesForTable(jt.tab, id, stored)
						if verr != nil {
							return verr
						}
						if err := emit(tabVals); err != nil {
							return err
						}
					}
				}
			} else if outer.Kind != KindNull {
				cur := indexCursors[level]
				if cur == nil {
					cur, err = db.NewIndexCursorForIndex(probe.idx)
					if err != nil {
						return err
					}
					indexCursors[level] = cur
				}
				if err := cur.SeekPrefix([]Value{outer}); err != nil {
					return err
				}
				for {
					payload, err := cur.Next()
					if err == io.EOF {
						break
					}
					if err != nil {
						return err
					}
					vals, err := DecodeRecord(payload)
					if err != nil {
						return err
					}
					if len(vals) == 0 || compareValues(vals[0], outer) != 0 {
						break
					}
					rowid := vals[len(vals)-1]
					if rowid.Kind != KindInt {
						return corruptf("join index entry has no rowid")
					}
					tabVals, exists, err := db.getRow(jt.tab, rowid.Int)
					if err != nil {
						return err
					}
					if !exists {
						continue
					}
					if err := emit(tabVals); err != nil {
						return err
					}
				}
			}
		} else {
			// The scan reuses its value buffer and emit copies what it keeps, so the
			// rowid alias is written in place and no row allocates.
			err := db.scanTableReuse(jt.tab, func(rowid int64, vals []Value) error {
				if jt.tab.RowidAlias >= 0 && jt.tab.RowidAlias < len(vals) {
					vals[jt.tab.RowidAlias] = Int(rowid)
				}
				return emit(vals)
			})
			if err != nil {
				return err
			}
		}
		if q.from[level].left && !matched {
			row := append([]Value(nil), flat...)
			for range jt.names {
				row = append(row, Null())
			}
			if jt.tab != nil {
				for range jt.tab.Columns {
					row = append(row, Null())
				}
			}
			return walk(level+1, row)
		}
		return nil
	}
	if err := walk(0, nil); err != nil {
		return nil, err
	}
	if rightFull {
		for ri, vals := range rightRows {
			if rightMatched[ri] {
				continue
			}
			flat := make([]Value, ts[1].offset)
			for i := range flat {
				flat[i] = Null()
			}
			flat = append(flat, vals...)
			if err := finish(flat); err != nil {
				return nil, err
			}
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

func joinHasOuter(from []fromItem) bool {
	for _, f := range from {
		if f.left || f.right || f.full {
			return true
		}
	}
	return false
}
