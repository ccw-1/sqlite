package sqlite

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

type indexPlan struct {
	// orderPrefix is how many leading ORDER BY terms the index supplies; the
	// caller sorts the remaining ones.
	orderPrefix int
	idx         *Index
	prefix      []Value // equality values on leading index columns
	rangeCol    int     // index column with lo/hi, -1 when none
	lo, hi      *Value
	loInc       bool
	hiInc       bool
	order       bool
	reverse     bool
	// points holds the values of an IN list on the column after the equality
	// prefix; each is sought separately. pointsCol is that column. It differs
	// from rangeCol when a later index column also carries a range.
	points       []Value
	pointsCol    int
	extraEq      []int
	cover        bool
	withoutRowid bool
	skip         int
	skipEq       []Value
	intersect    []*indexPlan
	or           []*indexPlan
}

func (db *DB) loadFrom(q *selectQuery) ([]joinTable, error) {
	items := q.from
	if len(items) == 0 {
		items = []fromItem{{table: q.table}}
	}
	ts := make([]joinTable, 0, len(items))
	offset := 0
	for _, f := range items {
		if f.funcName == "" && strings.HasPrefix(f.table, "pragma_") {
			f.funcName = f.table
			f.table = ""
		}
		// An eponymous module is usable without parentheses.
		if f.funcName == "" && (strings.EqualFold(f.table, "sqlite_stmt") || strings.EqualFold(f.table, "bytecode") || strings.EqualFold(f.table, "completion")) {
			f.funcName = strings.ToLower(f.table)
			f.table = ""
		}
		if f.funcName != "" {
			var names []string
			var rows [][]Value
			var err error
			if strings.HasPrefix(f.funcName, "pragma_") {
				names, rows, err = pragmaTableFunction(db, f.funcName, f.funcArgs)
			} else if f.funcName == "generate_series" {
				names, rows, err = generateSeriesRelation(f.funcArgs)
			} else if f.funcName == "json_each" || f.funcName == "json_tree" {
				names, rows, err = jsonEachRelation(f.funcName, f.funcArgs)
			} else if f.funcName == "fsdir" {
				names, rows, err = fsdirRelation(f.funcArgs)
			} else if f.funcName == "tables_used" {
				names, rows, err = db.tablesUsedRelation(f.funcArgs)
			} else if f.funcName == "bytecode" {
				names, rows, err = db.bytecodeRelation(f.funcArgs)
			} else if f.funcName == "sqlite_stmt" {
				names, rows, err = db.stmtRelation()
			} else if f.funcName == "completion" {
				names, rows, err = db.completionRelation(f.funcArgs)
			} else {
				return nil, fmt.Errorf("%w: table function %s", ErrNoTable, f.funcName)
			}
			if err != nil {
				return nil, err
			}
			alias := f.alias
			if alias == "" {
				alias = f.funcName
			}
			rid := 0
			if strings.HasPrefix(f.funcName, "pragma_") || f.funcName == "json_each" || f.funcName == "json_tree" || f.funcName == "generate_series" || f.funcName == "fsdir" || f.funcName == "tables_used" || f.funcName == "bytecode" || f.funcName == "sqlite_stmt" || f.funcName == "completion" {
				rid = len(names)
			}
			ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset, rowidExtra: rid})
			offset += len(names)
			continue
		}
		if f.schema != "" && !strings.EqualFold(f.schema, "main") && !strings.EqualFold(f.schema, "temp") {
			ad := db.attached[foldName(f.schema)]
			if ad == nil {
				return nil, fmt.Errorf("%w: no such database: %s", ErrNoTable, f.schema)
			}
			if db.attachedTx(ad) != nil {
				alias := f.alias
				if alias == "" {
					alias = f.table
				}
				rel, err := db.attachedRelationRows(ad, f.table, alias, offset)
				if err != nil {
					return nil, err
				}
				ts = append(ts, rel)
				offset += len(rel.names)
				continue
			}
			tab, err := ad.tableLookup(f.table)
			if err != nil {
				v := ad.viewLookup(f.table)
				if v == nil {
					return nil, err
				}
				r, err := ad.Query(v.Text)
				if err != nil {
					return nil, err
				}
				names := append([]string(nil), r.Columns()...)
				var rows [][]Value
				for r.Next() {
					rows = append(rows, append([]Value(nil), r.Values()...))
				}
				err = r.Err()
				r.Close()
				if err != nil {
					return nil, err
				}
				alias := f.alias
				if alias == "" {
					alias = f.table
				}
				ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset})
				offset += len(names)
				continue
			}
			names := make([]string, len(tab.Columns))
			for i, c := range tab.Columns {
				names[i] = c.Name
			}
			var rows [][]Value
			lease1, err := ad.readLock()
			if err != nil {
				return nil, err
			}
			err = ad.scanTable(tab, func(rowid int64, vals []Value) error {
				vals = append([]Value(nil), vals...)
				if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) {
					vals[tab.RowidAlias] = Int(rowid)
				}
				rows = append(rows, vals)
				return nil
			})
			ad.readUnlock(lease1)
			if err != nil {
				return nil, err
			}
			alias := f.alias
			if alias == "" {
				alias = f.table
			}
			jt := joinTable{rows: rows, names: names, alias: alias, offset: offset, fts: isBasicFTSModule(tab.Module), ftsTok: ftsTokenizerFor(tab),
				ftsTokens: db.ftsTokensGet(tab.Name)}
			if jt.fts && ftsRelationHidesText(tab) {
				jt.ftsHides = true
				jt.ftsContentless = ftsOptionsFor(tab).contentless()
				if virtualRowidModule(tab.Module) {
					jt.rowidExtra = len(names) * 2
				}
			} else if virtualRowidModule(tab.Module) {
				jt.rowidExtra = len(names)
			}
			ts = append(ts, jt)
			offset += len(names)
			continue
		}
		if f.subquery != "" {
			r, err := db.query(f.subquery)
			if err != nil {
				return nil, err
			}
			names := append([]string(nil), r.Columns()...)
			var rows [][]Value
			for r.Next() {
				rows = append(rows, append([]Value(nil), r.Values()...))
			}
			r.Close()
			ts = append(ts, joinTable{rows: rows, names: names, alias: f.alias, offset: offset})
			offset += len(names)
			continue
		}
		if (f.schema == "" || strings.EqualFold(f.schema, "main")) && isMainSchemaName(f.table) {
			entries, err := db.entries()
			if err != nil {
				return nil, err
			}
			names, rows := masterRelation(entries)
			rowidExtra := len(names)
			alias := f.alias
			if alias == "" {
				alias = f.table
			}
			ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset, rowidExtra: rowidExtra})
			offset += len(names)
			continue
		}
		if (f.schema == "" || strings.EqualFold(f.schema, "temp")) && (isTempSchemaName(f.table) || (strings.EqualFold(f.schema, "temp") && isMainSchemaName(f.table))) {
			if db.temp == nil {
				names, rows := masterRelation(nil)
				rowidExtra := len(names)
				alias := f.alias
				if alias == "" {
					alias = f.table
				}
				ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset, rowidExtra: rowidExtra})
				offset += len(names)
				continue
			}
			entries, err := db.temp.entries()
			if err != nil {
				return nil, err
			}
			names, rows := masterRelation(entries)
			rowidExtra := len(names)
			alias := f.alias
			if alias == "" {
				alias = f.table
			}
			ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset, rowidExtra: rowidExtra})
			offset += len(names)
			continue
		}
		if (f.schema == "" || strings.EqualFold(f.schema, "temp")) && db.temp != nil {
			if tt, ok := db.tempHasTable(f.table); ok {
				alias := f.alias
				if alias == "" {
					alias = f.table
				}
				rel, err := tempRelation(db.temp, tt, alias, offset)
				if err != nil {
					return nil, err
				}
				ts = append(ts, rel)
				offset += len(rel.names)
				continue
			}
			if v := db.temp.viewLookup(f.table); v != nil {
				r, err := db.temp.Query(v.Text)
				if err != nil {
					return nil, err
				}
				names := append([]string(nil), r.Columns()...)
				var rows [][]Value
				for r.Next() {
					rows = append(rows, append([]Value(nil), r.Values()...))
				}
				err = r.Err()
				r.Close()
				if err != nil {
					return nil, err
				}
				alias := f.alias
				if alias == "" {
					alias = f.table
				}
				ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset})
				offset += len(names)
				continue
			}
		}
		tab, err := db.tableLookup(f.table)
		if err != nil {
			v := db.viewLookup(f.table)
			if v == nil {
				return nil, err
			}
			r, err := db.query(v.Text)
			if err != nil {
				return nil, err
			}
			names := append([]string(nil), r.Columns()...)
			if len(v.Columns) == len(names) {
				names = append([]string(nil), v.Columns...)
			}
			var rows [][]Value
			for r.Next() {
				rows = append(rows, append([]Value(nil), r.Values()...))
			}
			r.Close()
			alias := f.alias
			if alias == "" {
				alias = f.table
			}
			ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset})
			offset += len(names)
			continue
		}
		if tab.Virtual {
			names, rows, err := virtualTableRelation(db, tab, q)
			if err != nil {
				return nil, err
			}
			alias := f.alias
			if alias == "" {
				alias = f.table
			}
			jt := joinTable{rows: rows, names: names, alias: alias, offset: offset, fts: isBasicFTSModule(tab.Module), ftsTok: ftsTokenizerFor(tab),
				ftsTokens: db.ftsTokensGet(tab.Name)}
			if jt.fts && ftsRelationHidesText(tab) {
				jt.ftsHides = true
				jt.ftsContentless = ftsOptionsFor(tab).contentless()
				if virtualRowidModule(tab.Module) {
					jt.rowidExtra = len(names) * 2
				}
			} else if virtualRowidModule(tab.Module) {
				jt.rowidExtra = len(names)
			}
			ts = append(ts, jt)
			offset += len(names)
			continue
		}
		alias := f.alias
		if alias == "" {
			alias = f.table
		}
		ts = append(ts, joinTable{tab: tab, alias: alias, offset: offset})
		offset += len(tab.Columns)
	}
	for i := 1; i < len(ts); i++ {
		f := items[i]
		if !f.natural && len(f.using) == 0 {
			continue
		}
		on, err := joinSpecCondition(ts, i, f)
		if err != nil {
			return nil, err
		}
		items[i].on = on
		if i < len(q.from) {
			q.from[i].on = on
		}
	}
	if len(q.corr) > 0 {
		last := &ts[len(ts)-1]
		for _, c := range q.corr {
			last.extra = append(last.extra, c.placeholder)
		}
	}
	return ts, nil
}

type indexRow struct {
	rowid int64
	vals  []Value
}

func (db *DB) queryWithIndex(q *selectQuery, tab *Table) (*Rows, bool, error) {
	plan, err := db.chooseIndex(q, tab)
	if err != nil || plan == nil {
		return nil, false, err
	}
	if len(plan.intersect) > 0 {
		rows, err := db.queryIntersect(q, tab, plan.intersect)
		return rows, true, err
	}
	var rows []indexRow
	if len(plan.or) > 0 {
		seen := make(map[int64]bool)
		for _, sub := range plan.or {
			part, err := db.scanIndexPlan(q, tab, sub)
			if err != nil {
				return nil, false, err
			}
			for _, r := range part {
				if seen[r.rowid] {
					continue
				}
				seen[r.rowid] = true
				rows = append(rows, r)
			}
		}
	} else {
		rows, err = db.scanIndexPlan(q, tab, plan)
		if err != nil {
			return nil, false, err
		}
	}
	q2 := *q
	if plan.order && plan.orderPrefix >= len(q.order) {
		// The scan supplies the whole order.
		q2.order = nil
	}
	// With a prefix only the leading terms are ordered by the scan, so the
	// sorter still runs over the whole order; it short-circuits on the prefix
	// and the result is the same total order.
	out, err := runQuery(&q2, tab, func(_ *Table, fn func(int64, []Value) error) error {
		for _, r := range rows {
			if err := fn(r.rowid, r.vals); err != nil {
				return err
			}
		}
		return nil
	})
	return out, true, err
}

func (db *DB) scanIndexPlan(q *selectQuery, tab *Table, plan *indexPlan) ([]indexRow, error) {
	if plan.skip > 0 {
		return db.scanSkipIndexPlan(q, tab, plan)
	}

	cur, err := db.NewIndexCursorForIndex(plan.idx)
	if err != nil {
		return nil, err
	}
	cur.rev = plan.reverse
	if len(plan.points) > 0 {
		// One seek per IN value; a range would read everything between them.
		var out []indexRow
		seek := make([]Value, 0, len(plan.prefix)+1)
		for _, point := range plan.points {
			seek = append(append(seek[:0], plan.prefix...), point)
			seekErr := cur.SeekPrefix(seek)
			if plan.reverse {
				seekErr = cur.SeekPrefixReverse(seek)
			}
			if seekErr != nil {
				return nil, seekErr
			}
			part, err := db.collectIndexRows(q, tab, plan, cur, len(seek)-1, &point)
			if err != nil {
				return nil, err
			}
			out = append(out, part...)
		}
		return out, nil
	}
	seek := plan.prefix
	if plan.rangeCol >= 0 && plan.lo != nil {
		seek = append(append([]Value(nil), plan.prefix...), *plan.lo)
	}
	if len(seek) > 0 {
		if plan.reverse {
			// A reverse walk needs the seek armed at the prefix's last key.
			if err := cur.SeekPrefixReverse(seek); err != nil {
				return nil, err
			}
		} else if err := cur.SeekPrefix(seek); err != nil {
			return nil, err
		}
	}
	return db.collectIndexRows(q, tab, plan, cur, -1, nil)
}

// collectIndexRows reads rows from a positioned index cursor. With stop set,
// the walk ends when the key at stopCol differs from it, which bounds one IN
// seek.
func (db *DB) collectIndexRows(q *selectQuery, tab *Table, plan *indexPlan, cur *indexCursor, stopCol int, stop *Value) ([]indexRow, error) {
	var rows []indexRow
	var valBuf []Value
	for {
		payload, err := cur.Next()
		if err == io.EOF {
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
		vals, err := DecodeRecordInto(valBuf, payload)
		if err != nil {
			return nil, err
		}
		valBuf = vals[:0]
		if len(vals) < 2 {
			return nil, corruptf("index entry has %d values", len(vals))
		}
		if stop != nil {
			if stopCol < 0 || stopCol >= len(vals) {
				return rows, nil
			}
			if compareIndexValue(vals[stopCol], *stop, collAt(plan.idx.Collations, stopCol)) != 0 {
				return rows, nil
			}
		}
		prefixOK := true
		for i, v := range plan.prefix {
			if i >= len(vals) || compareIndexValue(vals[i], v, collAt(plan.idx.Collations, i)) != 0 {
				prefixOK = false
				return rows, nil
			}
		}
		if !prefixOK {
			return rows, nil
		}
		if plan.rangeCol >= 0 && plan.rangeCol < len(plan.idx.cols) {
			if plan.hi != nil {
				c := compareValues(vals[plan.rangeCol], *plan.hi)
				if c > 0 || (c == 0 && !plan.hiInc) {
					break
				}
			}
			if plan.lo != nil {
				c := compareValues(vals[plan.rangeCol], *plan.lo)
				if c < 0 || (c == 0 && !plan.loInc) {
					continue
				}
			}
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
	return rows, nil
}

func (db *DB) chooseIndex(q *selectQuery, tab *Table) (*indexPlan, error) {
	if tab.RootPage == 0 {
		return nil, nil
	}
	hint := ""
	notIndexed := false
	if len(q.from) > 0 {
		hint = q.from[0].indexedBy
		notIndexed = q.from[0].notIndexed
	}
	if notIndexed {
		return nil, nil
	}
	if hint == "" {
		// A rowid equality or IN list is a direct table b-tree seek and beats
		// a secondary index, which C also chooses for this shape.
		if r, ok := rowidBounds(tab, q.where); ok && (r.in || r.hasLo && r.hasHi && r.lo == r.hi && r.loInc && r.hiInc) {
			return nil, nil
		}
	}
	indexes, err := db.indexes()
	if err != nil {
		return nil, err
	}
	terms := andTerms(q.where)
	stats := db.loadIndexStats()
	var best *indexPlan
	var bestEst int64 = -1
	var skipBest *indexPlan
	var skipEst int64 = -1
	var candidates []*indexPlan
	foundHint := false
	for _, idx := range indexes {
		if !idx.Supported || foldName(idx.Table) != foldName(tab.Name) {
			continue
		}
		if hint != "" {
			if !strings.EqualFold(idx.Name, hint) {
				continue
			}
			foundHint = true
		}
		if err := idx.resolve(tab); err != nil || len(idx.cols) == 0 {
			continue
		}
		if !indexPredicateImplied(idx, terms) {
			if hint != "" {
				// A hint that names a partial index the query does not imply
				// cannot be honoured; the C library refuses such a statement.
				return nil, fmt.Errorf("%w: no query solution", ErrSyntax)
			}
			continue
		}
		plan := &indexPlan{idx: idx, rangeCol: -1}
		eq := make([]Value, len(idx.cols))
		hasEq := make([]bool, len(idx.cols))
		var lo, hi *Value
		loInc, hiInc := true, true
		applyRef := func(pos int, val Value, op string) {
			if pos < 0 || pos >= len(idx.cols) {
				return
			}
			if idx.cols[pos] >= 0 && idx.cols[pos] < len(tab.Columns) {
				val = applyAffinityValue(val, affinityOfType(tab.Columns[idx.cols[pos]].Type))
			}
			if op == "=" || op == "==" {
				eq[pos] = val
				hasEq[pos] = true
				return
			}
			if descAt(idx.Desc, pos) || (collAt(idx.Collations, pos) != "" && collAt(idx.Collations, pos) != "BINARY") {
				return
			}
			if pos == plan.rangeCol || plan.rangeCol < 0 {
				switch op {
				case ">":
					v := val
					lo, loInc, plan.rangeCol = &v, false, pos
				case ">=":
					v := val
					lo, loInc, plan.rangeCol = &v, true, pos
				case "<":
					v := val
					hi, hiInc, plan.rangeCol = &v, false, pos
				case "<=":
					v := val
					hi, hiInc, plan.rangeCol = &v, true, pos
				}
			}
		}
		for _, term := range terms {
			// A BETWEEN is two range bounds on one column.
			if bt, ok := term.(*qbetween); ok && !bt.not {
				pos := indexTermPosition(idx, bt.left)
				if pos < 0 {
					continue
				}
				if v, ok := constantValue(bt.lo); ok {
					applyRef(pos, v, ">=")
				}
				if v, ok := constantValue(bt.hi); ok {
					applyRef(pos, v, "<=")
				}
				continue
			}
			pos, val, op, ok := comparisonIndexTerm(term, idx)
			if !ok {
				continue
			}
			applyRef(pos, val, op)
		}
		for i := 0; i < len(idx.cols); i++ {
			if !hasEq[i] {
				break
			}
			plan.prefix = append(plan.prefix, eq[i])
		}
		if plan.rangeCol >= 0 && plan.rangeCol < len(plan.prefix) {
			plan.rangeCol = -1
			lo, hi = nil, nil
		}
		if pointEligible(idx, len(plan.prefix)) {
			for _, term := range terms {
				in, ok := term.(*inExpr)
				if !ok || in.not || len(in.list) == 0 {
					continue
				}
				pos := indexTermPosition(idx, in.left)
				if pos != len(plan.prefix) {
					continue
				}
				if plan.rangeCol >= 0 && plan.rangeCol <= pos {
					continue
				}
				var vals []Value
				okAll := true
				for _, item := range in.list {
					v, ok := constantValue(item)
					if !ok {
						okAll = false
						break
					}
					if v.Kind == KindNull {
						continue
					}
					if idx.cols[pos] >= 0 && idx.cols[pos] < len(tab.Columns) {
						v = applyAffinityValue(v, affinityOfType(tab.Columns[idx.cols[pos]].Type))
					}
					vals = append(vals, v)
				}
				if !okAll || len(vals) == 0 {
					continue
				}
				seen := make(map[string]bool, len(vals))
				sort.Slice(vals, func(a, b int) bool { return compareIndexValue(vals[a], vals[b], collAt(idx.Collations, pos)) < 0 })
				uniq := vals[:0]
				for _, v := range vals {
					k := string(encodeRecord([]Value{v}))
					if seen[k] {
						continue
					}
					seen[k] = true
					uniq = append(uniq, v)
				}
				plan.points = uniq
				plan.pointsCol = pos
				if plan.rangeCol < 0 {
					plan.rangeCol = pos
				}
				// An ORDER BY on this column, descending, is served by visiting
				// the values from the largest and each prefix backwards, which is
				// what the C library plans.
				if len(q.order) == 1 && q.order[0].desc && !descAt(idx.Desc, pos) {
					if c, ok := q.order[0].expr.(*qcol); ok {
						if p := indexTermPosition(idx, c); p == pos && sameQExpr(q.order[0].expr, c) {
							if coll := exprCollation(c); coll == "" || coll == "BINARY" {
								for i, j := 0, len(uniq)-1; i < j; i, j = i+1, j-1 {
									uniq[i], uniq[j] = uniq[j], uniq[i]
								}
								plan.order = true
								plan.orderPrefix = 1
								plan.reverse = true
							}
						}
					}
				}
				break
			}
		}
		// A range on a later index column cannot be sought without a
		// contiguous equality or IN prefix before it. Leave it to the
		// residual WHERE evaluation rather than seeking with the wrong key.
		if plan.rangeCol > len(plan.prefix) && len(plan.points) == 0 {
			plan.rangeCol = -1
			lo, hi = nil, nil
		}
		if len(plan.points) > 0 {
			for pos := plan.pointsCol + 1; pos < len(idx.cols); pos++ {
				if pos == plan.rangeCol {
					continue
				}
				if !hasEq[pos] {
					break
				}
				plan.extraEq = append(plan.extraEq, pos)
			}
		}
		plan.lo, plan.hi, plan.loInc, plan.hiInc = lo, hi, loInc, hiInc
		if len(q.order) > 0 {
			if orderSatisfiedByPlan(q.order, tab, idx, plan) {
				// Every term names a column an equality pins to one value, so
				// the scan visits one value per term and needs no sorter.
				plan.order = true
				plan.orderPrefix = len(q.order)
			} else if n := orderMatchesIndexPrefix(q.order, idx, len(plan.prefix)); n > 0 {
				// The index supplies the leading terms of the order; the rest
				// are sorted, and because the sort is stable the prefix order is
				// kept.
				plan.order = true
				plan.orderPrefix = n
			}
			if !plan.order && len(plan.prefix) == 0 && plan.rangeCol < 0 && orderMatchesIndexReverse(q.order, idx) {
				// A reversed index scan supplies the order without a sorter.
				plan.order = true
				plan.orderPrefix = len(q.order)
				plan.reverse = true
			}
		}
		plan.cover = indexCoversQuery(q, tab, idx)
		plan.withoutRowid = tab.WithoutRowid
		if len(plan.prefix) == 0 && plan.rangeCol < 0 && !plan.order {
			if sp := buildSkipPlan(idx, eq, hasEq); sp != nil {
				sp.cover = indexCoversQuery(q, tab, idx)
				est := indexSkipEstimate(sp, stats[foldName(idx.Name)])
				if skipBest == nil || est >= 0 && (skipEst < 0 || est < skipEst) {
					skipBest = sp
					skipEst = est
				}
			}
			continue
		}
		candidates = append(candidates, plan)
		est := indexPlanEstimate(plan, stats[foldName(idx.Name)])
		if est >= 0 && len(q.order) > 0 && (!plan.order || plan.orderPrefix < len(q.order)) {
			// Leaving the order to a sorter costs more than the row estimate
			// alone suggests. C pays that cost unless the index supplies the
			// whole order.
			est *= 2
		}
		if best == nil || est >= 0 && (bestEst < 0 || est < bestEst) ||
			(est == bestEst || est < 0 && bestEst < 0) && indexPlanScore(plan) > indexPlanScore(best) {
			best = plan
			bestEst = est
		}
	}
	if skipBest != nil && (best == nil || best.order && len(best.prefix) == 0 && best.rangeCol < 0) {
		best = skipBest
		bestEst = skipEst
	}
	if plan := db.buildOrPlan(q, tab); plan != nil {
		return plan, nil
	}
	if best != nil && !tab.WithoutRowid && bestEst < 0 && !best.order && len(best.prefix) < 2 {
		ip := buildIntersection(candidates)
		if ip != nil {
			return ip, nil
		}
	}
	if hint != "" && best == nil {
		if !foundHint {
			return nil, fmt.Errorf("%w: no such index: %s", ErrNoTable, hint)
		}
		for _, idx := range indexes {
			if idx.Supported && foldName(idx.Table) == foldName(tab.Name) && strings.EqualFold(idx.Name, hint) {
				if err := idx.resolve(tab); err == nil {
					return &indexPlan{idx: idx, rangeCol: -1}, nil
				}
			}
		}
	}
	return best, nil
}

func buildIntersection(candidates []*indexPlan) *indexPlan {
	var first, second *indexPlan
	for _, p := range candidates {
		if len(p.prefix) < 1 || p.rangeCol >= 0 || p.idx == nil || len(p.idx.cols) == 0 {
			continue
		}
		col := p.idx.cols[0]
		if first == nil {
			first = p
			continue
		}
		if first.idx.cols[0] != col {
			second = p
			break
		}
	}
	if first == nil || second == nil {
		return nil
	}
	return &indexPlan{
		idx:       first.idx,
		intersect: []*indexPlan{first, second},
	}
}

func indexColumnPosition(idx *Index, col int) int {
	for i, c := range idx.cols {
		if c == col {
			return i
		}
	}
	return -1
}

// orderSatisfiedByPlan reports whether the scan already produces the requested
// order: every term is either a column an equality pins to one value, or the
// rowid when the equality prefix covers the whole index key, so that entries
// differ only by rowid. A descending rowid term walks the index backwards.
func orderSatisfiedByPlan(order []orderTerm, tab *Table, idx *Index, plan *indexPlan) bool {
	if len(order) == 0 || len(plan.prefix) == 0 {
		return false
	}
	needReverse := false
	for _, o := range order {
		c, ok := o.expr.(*qcol)
		if !ok {
			return false
		}
		if pos := indexTermPosition(idx, c); pos >= 0 && pos < len(plan.prefix) {
			continue
		}
		if tab.RowidAlias >= 0 && c.idx == tab.RowidAlias && len(plan.prefix) == len(idx.cols) {
			// A prefix covering the whole index key leaves rowid order; descending
			// walks the index backwards.
			if o.desc {
				needReverse = true
			}
			continue
		}
		return false
	}
	if needReverse {
		if len(plan.points) > 0 || plan.rangeCol >= 0 {
			return false
		}
		plan.reverse = true
	}
	return true
}

func indexTermPosition(idx *Index, e qexpr) int {
	for i := range idx.exprs {
		if idx.cols[i] >= 0 {
			if c, ok := e.(*qcol); ok && c.idx == idx.cols[i] {
				return i
			}
			continue
		}
		if sameQExpr(e, idx.exprs[i]) {
			return i
		}
	}
	return -1
}

func comparisonImplies(t, p *qbin) bool {
	if !sameQExpr(t.left, p.left) {
		return false
	}
	tv, tok := constantValue(t.right)
	pv, pok := constantValue(p.right)
	if !tok || !pok {
		return false
	}
	c := compareValues(tv, pv)
	switch p.op {
	case ">":
		return t.op == ">" && c > 0 || t.op == ">=" && c > 0
	case ">=":
		return t.op == ">" && c >= 0 || t.op == ">=" && c >= 0
	case "<":
		return t.op == "<" && c < 0 || t.op == "<=" && c < 0
	case "<=":
		return t.op == "<" && c <= 0 || t.op == "<=" && c <= 0
	case "=", "==":
		return (t.op == "=" || t.op == "==") && c == 0
	}
	return false
}

func sameQExpr(a, b qexpr) bool {
	switch x := a.(type) {
	case *qcol:
		y, ok := b.(*qcol)
		return ok && x.idx >= 0 && x.idx == y.idx
	case *qlit:
		y, ok := b.(*qlit)
		return ok && compareValues(x.v, y.v) == 0
	case *qneg:
		y, ok := b.(*qneg)
		return ok && sameQExpr(x.e, y.e)
	case *qnot:
		y, ok := b.(*qnot)
		return ok && sameQExpr(x.e, y.e)
	case *qisnull:
		y, ok := b.(*qisnull)
		return ok && x.not == y.not && sameQExpr(x.e, y.e)
	case *qisbool:
		y, ok := b.(*qisbool)
		return ok && x.want == y.want && sameQExpr(x.e, y.e)
	case *qbin:
		y, ok := b.(*qbin)
		return ok && x.op == y.op && sameQExpr(x.left, y.left) && sameQExpr(x.right, y.right)
	case *qarith:
		y, ok := b.(*qarith)
		return ok && x.op == y.op && sameQExpr(x.left, y.left) && sameQExpr(x.right, y.right)
	case *qlike:
		y, ok := b.(*qlike)
		if !ok || x.glob != y.glob || x.not != y.not || !sameQExpr(x.left, y.left) || !sameQExpr(x.pattern, y.pattern) || !sameQExpr(x.escape, y.escape) {
			return false
		}
		return true
	case *qbetween:
		y, ok := b.(*qbetween)
		return ok && x.not == y.not && sameQExpr(x.left, y.left) && sameQExpr(x.lo, y.lo) && sameQExpr(x.hi, y.hi)
	case *qcast:
		y, ok := b.(*qcast)
		return ok && x.typ == y.typ && sameQExpr(x.e, y.e)
	case *qcollate:
		y, ok := b.(*qcollate)
		return ok && strings.EqualFold(x.coll, y.coll) && sameQExpr(x.e, y.e)
	case *qcase:
		y, ok := b.(*qcase)
		if !ok || len(x.whens) != len(y.whens) || !sameQExpr(x.base, y.base) || !sameQExpr(x.els, y.els) {
			return false
		}
		for i := range x.whens {
			if !sameQExpr(x.whens[i].when, y.whens[i].when) || !sameQExpr(x.whens[i].then, y.whens[i].then) {
				return false
			}
		}
		return true
	case *funcExpr:
		y, ok := b.(*funcExpr)
		if !ok || !strings.EqualFold(x.name, y.name) || len(x.args) != len(y.args) {
			return false
		}
		for i := range x.args {
			if !sameQExpr(x.args[i], y.args[i]) {
				return false
			}
		}
		return true
	}
	return false
}

func indexPredicateImplied(idx *Index, terms []qexpr) bool {
	if !idx.Partial || idx.where == nil {
		return true
	}
	return predicateImplied(idx.where, terms)
}

func predicateImplied(pred qexpr, terms []qexpr) bool {
	for _, term := range terms {
		if sameQExpr(term, pred) {
			return true
		}
	}
	if b, ok := pred.(*qbin); ok {
		if b.op == "AND" {
			return predicateImplied(b.left, terms) && predicateImplied(b.right, terms)
		}
		for _, term := range terms {
			if t, ok := term.(*qbin); ok && comparisonImplies(t, b) {
				return true
			}
		}
	}
	if n, ok := pred.(*qisnull); ok && n.not {
		for _, term := range terms {
			if b, ok := term.(*qbin); ok {
				switch b.op {
				case "=", "==", ">", ">=", "<", "<=":
					if sameQExpr(b.left, n.e) || sameQExpr(b.right, n.e) {
						return true
					}
				}
			}
		}
	}
	return false
}

// orderMatchesIndexPrefix returns how many leading terms of order the index
// supplies, starting at the first key column or at prefixLen.
func orderMatchesIndexPrefix(order []orderTerm, idx *Index, prefixLen int) int {
	try := func(start int) int {
		n := 0
		for _, o := range order {
			if start+n >= len(idx.cols) {
				break
			}
			if o.desc != descAt(idx.Desc, start+n) {
				break
			}
			if o.nullsSet && o.nullsFirst != !o.desc {
				break
			}
			coll := collAt(idx.Collations, start+n)
			if coll != "" && coll != "BINARY" {
				break
			}
			if start+n >= len(idx.exprs) || !sameQExpr(o.expr, idx.exprs[start+n]) {
				break
			}
			n++
		}
		return n
	}
	if n := try(0); n > 0 {
		return n
	}
	if prefixLen > 0 {
		return try(prefixLen)
	}
	return 0
}

func orderMatchesIndex(order []orderTerm, idx *Index, prefixLen int) bool {
	try := func(start int) bool {
		for i, o := range order {
			if start+i >= len(idx.cols) {
				return false
			}
			if o.desc != descAt(idx.Desc, start+i) {
				return false
			}
			if o.nullsSet && o.nullsFirst != !o.desc {
				return false
			}
			coll := collAt(idx.Collations, start+i)
			if coll != "" && coll != "BINARY" {
				return false
			}
			if start+i >= len(idx.exprs) || !sameQExpr(o.expr, idx.exprs[start+i]) {
				return false
			}
		}
		return true
	}
	if try(0) {
		return true
	}
	if prefixLen > 0 && try(prefixLen) {
		return true
	}
	return false
}

// orderMatchesIndexReverse reports whether walking the index backwards gives
// the requested order: every term must run opposite to its index column.
func orderMatchesIndexReverse(order []orderTerm, idx *Index) bool {
	if len(idx.cols) == 0 || len(order) > len(idx.cols) {
		return false
	}
	for i, o := range order {
		if o.desc == descAt(idx.Desc, i) {
			return false
		}
		if o.nullsSet && o.nullsFirst != o.desc {
			return false
		}
		coll := collAt(idx.Collations, i)
		if coll != "" && coll != "BINARY" {
			return false
		}
		if i >= len(idx.exprs) || !sameQExpr(o.expr, idx.exprs[i]) {
			return false
		}
	}
	return true
}

// chooseGroupIndex picks an index that covers every column a grouped or
// DISTINCT query reads, so the scan never visits the table. ORDER BY is left to
// the grouping and distinct phases, which sort after grouping.
func (db *DB) chooseGroupIndex(q *selectQuery, tab *Table) *indexPlan {
	if tab == nil || tab.RootPage == 0 || (len(q.group) == 0 && !q.distinct) || q.hasWindow() {
		return nil
	}
	if len(q.from) > 0 && (q.from[0].indexedBy != "" || q.from[0].notIndexed) {
		return nil
	}
	// A covering plan with equality or range bounds is better than a plain
	// covering scan: it reads fewer entries.
	if p, err := db.chooseIndex(q, tab); err == nil && p != nil && p.cover && (len(p.prefix) > 0 || p.rangeCol >= 0) {
		return p
	}
	indexes, err := db.indexes()
	if err != nil {
		return nil
	}
	var best *indexPlan
	bestMatch := -1
	for _, idx := range indexes {
		if !idx.Supported || foldName(idx.Table) != foldName(tab.Name) {
			continue
		}
		if err := idx.resolve(tab); err != nil || len(idx.cols) == 0 || idx.HasExpr || idx.Partial {
			continue
		}
		if !indexCoversQuery(q, tab, idx) {
			continue
		}
		// A leading match on the group (or distinct) expressions is better.
		match := 0
		keys := q.group
		if len(keys) == 0 {
			for _, it := range q.items {
				if c, ok := it.expr.(*qcol); ok {
					keys = append(keys, c)
				}
			}
		}
		for i := 0; i < len(keys) && i < len(idx.cols); i++ {
			if i < len(idx.exprs) && sameQExpr(keys[i], idx.exprs[i]) {
				match++
				continue
			}
			break
		}
		if best == nil || match > bestMatch {
			best = &indexPlan{idx: idx, cover: true, rangeCol: -1}
			bestMatch = match
		}
	}
	return best
}

// rowidOrderTerm reports the requested direction when the ORDER BY is exactly
// the table rowid, which a table scan can serve in either direction.
func rowidOrderTerm(q *selectQuery, tab *Table) (desc bool, ok bool) {
	if tab == nil || tab.WithoutRowid || len(q.order) != 1 {
		return false, false
	}
	c, isCol := q.order[0].expr.(*qcol)
	if !isCol {
		return false, false
	}
	if c.idx == -1 || tab.RowidAlias >= 0 && c.idx == tab.RowidAlias {
		return q.order[0].desc, true
	}
	if c.idx >= len(tab.Columns) && isRowidName(c.name) {
		return q.order[0].desc, true
	}
	return false, false
}

// pkOrderServed reports whether a scan of a WITHOUT ROWID table supplies the whole ORDER BY
// clause. Such a table's rows are stored in primary key order, so an ascending order over a
// leading run of its key columns needs no sorter. It also reports how many leading terms the
// key supplies, which the plan description needs.
func pkOrderServed(tab *Table, order []orderTerm) (bool, int) {
	served, prefix, _ := pkOrderDirection(tab, order)
	return served, prefix
}

// pkOrderDirection is pkOrderServed and also reports whether the order needs the key read
// backwards: every term descending supplies ORDER BY over the key when the rows are walked in
// reverse, as the C library does with one backwards scan.
func pkOrderDirection(tab *Table, order []orderTerm) (bool, int, bool) {
	return pkOrderDirectionFrom(tab, order, 0)
}

// pkOrderDirectionFrom is pkOrderDirection for a scan that already pins the first off key
// columns: the order may then start at key column off, as WHERE k1 = ? ORDER BY k2 does.
func pkOrderDirectionFrom(tab *Table, order []orderTerm, off int) (served bool, prefix int, reverse bool) {
	prefix = 0
	if tab == nil || !tab.WithoutRowid || len(order) == 0 || len(tab.PKOrder) <= off {
		return false, 0, false
	}
	keyCols := tab.PKOrder[off:]
	desc := order[0].desc
	for i, o := range order {
		if i >= len(keyCols) {
			return false, prefix, desc
		}
		c, ok := o.expr.(*qcol)
		if !ok || o.desc != desc || o.nullsSet {
			return false, prefix, desc
		}
		if coll := exprCollation(o.expr); coll != "" && !strings.EqualFold(coll, "BINARY") {
			return false, prefix, desc
		}
		name := ""
		switch {
		case c.idx >= 0 && c.idx < len(tab.Columns):
			name = tab.Columns[c.idx].Name
		default:
			name = c.name
		}
		if !strings.EqualFold(name, keyCols[i]) {
			return false, prefix, desc
		}
		prefix = i + 1
	}
	return prefix == len(order), prefix, desc
}

// pkPrefixValues returns the values a WHERE clause pins for a leading run of a WITHOUT ROWID
// table's primary key, with the column affinity applied, so the scan can seek instead of walking
// the table. It stops at the first key column the clause does not pin to a constant.
func pkPrefixValues(tab *Table, where qexpr) []Value {
	if tab == nil || !tab.WithoutRowid || where == nil || len(tab.PKOrder) == 0 {
		return nil
	}
	terms := andTerms(where)
	var out []Value
	for _, name := range tab.PKOrder {
		ci := -1
		for i, c := range tab.Columns {
			if strings.EqualFold(c.Name, name) {
				ci = i
				break
			}
		}
		if ci < 0 {
			return out
		}
		var found Value
		ok := false
		for _, term := range terms {
			b, isBin := term.(*qbin)
			if !isBin || (b.op != "=" && b.op != "==") {
				continue
			}
			col, val := b.left, b.right
			if c, isCol := b.right.(*qcol); isCol && c.idx == ci {
				col, val = b.right, b.left
			}
			c, isCol := col.(*qcol)
			if !isCol || c.idx != ci {
				continue
			}
			v, isConst := constantValue(val)
			if !isConst || v.Kind == KindNull {
				continue
			}
			found, ok = applyAffinityValue(v, affinityOfType(tab.Columns[ci].Type)), true
			break
		}
		if !ok {
			return out
		}
		out = append(out, found)
	}
	return out
}

func indexPlanScore(p *indexPlan) int {
	score := len(p.prefix) * 100
	if len(p.points) > 0 {
		score += 100
	}
	score += len(p.extraEq) * 50
	if p.rangeCol >= 0 {
		score += 30
	}
	if p.lo != nil || p.hi != nil {
		score += 10
	}
	if p.order {
		// The number of ORDER BY terms the index supplies decides between plans that are
		// otherwise equal: an index that serves two terms of the order beats one that
		// serves the first and leaves the rest to a sorter. Scoring a flat amount here
		// made the two tie, and the earlier index won. Avoiding a sorter is worth
		// more than a range, but less than an equality prefix.
		score += 50 + p.orderPrefix*5
	}
	return score
}

func andTerms(e qexpr) []qexpr {
	if e == nil {
		return nil
	}
	if b, ok := e.(*qbin); ok && b.op == "AND" {
		return append(andTerms(b.left), andTerms(b.right)...)
	}
	return []qexpr{e}
}

func comparisonIndexTerm(e qexpr, idx *Index) (pos int, val Value, op string, ok bool) {
	// x IS NULL is an equality against NULL, which an index can serve.
	if n, isNull := e.(*qisnull); isNull && !n.not {
		if p := indexTermPosition(idx, n.e); p >= 0 {
			return p, Null(), "=", true
		}
		return -1, Value{}, "", false
	}
	b, ok := e.(*qbin)
	if !ok {
		return -1, Value{}, "", false
	}
	switch b.op {
	case "=", "==", "<", "<=", ">", ">=":
	case "IS":
		// x IS NULL is an equality against NULL, which an index can serve; any
		// other IS is not an indexable comparison.
		if p := indexTermPosition(idx, b.left); p >= 0 {
			if v, isConst := constantValue(b.right); isConst && v.Kind == KindNull {
				return p, v, "=", true
			}
		}
		if p := indexTermPosition(idx, b.right); p >= 0 {
			if v, isConst := constantValue(b.left); isConst && v.Kind == KindNull {
				return p, v, "=", true
			}
		}
		return -1, Value{}, "", false
	default:
		return -1, Value{}, "", false
	}
	if p := indexTermPosition(idx, b.left); p >= 0 {
		if v, isConst := constantValue(b.right); isConst {
			return p, v, b.op, true
		}
	}
	if p := indexTermPosition(idx, b.right); p >= 0 {
		if v, isConst := constantValue(b.left); isConst {
			flip := map[string]string{"<": ">", "<=": ">=", ">": "<", ">=": "<=", "=": "=", "==": "=="}
			return p, v, flip[b.op], true
		}
	}
	return -1, Value{}, "", false
}

func constantValue(e qexpr) (Value, bool) {
	if hasColumnRef(e) {
		return Value{}, false
	}
	v, err := e.eval(0, nil)
	if err != nil {
		return Value{}, false
	}
	return v, true
}

func hasColumnRef(e qexpr) bool {
	found := false
	walkExpr(e, func(n qexpr) {
		if _, ok := n.(*qcol); ok {
			found = true
		}
	})
	return found
}

var _ = fmt.Sprintf

// joinSpecCondition builds the equality ON expression for USING or NATURAL and
// hides the right-hand copies of the joined columns.
func joinSpecCondition(ts []joinTable, right int, f fromItem) (qexpr, error) {
	rightTable := &ts[right]
	names := f.using
	if f.natural {
		names = nil
		for i := range joinColumnNames(rightTable) {
			name := joinColumnName(rightTable, i)
			if name == "" {
				continue
			}
			if _, err := joinLeftColumn(ts[:right], name); err == nil {
				names = append(names, name)
			}
		}
	}
	if rightTable.hidden == nil {
		rightTable.hidden = make([]bool, joinColumnCount(rightTable))
	}
	var cond qexpr
	for _, name := range names {
		li, err := joinLeftColumn(ts[:right], name)
		if err != nil {
			return nil, err
		}
		ri := joinColumnIndexAll(rightTable, name)
		if ri < 0 {
			return nil, fmt.Errorf("%w: no such column: %s", ErrNoTable, name)
		}
		rightTable.hidden[ri] = true
		eq := &qbin{op: "=", left: &qcol{idx: li}, right: &qcol{idx: rightTable.offset + ri}}
		if cond == nil {
			cond = eq
		} else {
			cond = &qbin{op: "AND", left: cond, right: eq}
		}
	}
	return cond, nil
}

func joinLeftColumn(ts []joinTable, name string) (int, error) {
	found := -1
	for i := range ts {
		for c := 0; c < joinColumnCount(&ts[i]); c++ {
			if joinHidden(&ts[i], c) || joinColumnName(&ts[i], c) == "" {
				continue
			}
			if foldName(joinColumnName(&ts[i], c)) != foldName(name) {
				continue
			}
			if found >= 0 {
				return 0, fmt.Errorf("%w: ambiguous column: %s", ErrNoTable, name)
			}
			found = ts[i].offset + c
		}
	}
	if found < 0 {
		return 0, fmt.Errorf("%w: no such column: %s", ErrNoTable, name)
	}
	return found, nil
}

func joinColumnCount(jt *joinTable) int {
	if jt.tab != nil {
		return len(jt.tab.Columns) + len(jt.extra)
	}
	return len(jt.names) + len(jt.extra)
}

func joinColumnName(jt *joinTable, i int) string {
	if i < 0 {
		return ""
	}
	if jt.tab != nil {
		if i < len(jt.tab.Columns) {
			return jt.tab.Columns[i].Name
		}
		i -= len(jt.tab.Columns)
	} else {
		if i < len(jt.names) {
			return jt.names[i]
		}
		i -= len(jt.names)
	}
	if i < len(jt.extra) {
		return jt.extra[i]
	}
	return ""
}

func joinColumnNames(jt *joinTable) []string {
	n := joinColumnCount(jt)
	out := make([]string, n)
	for i := range out {
		out[i] = joinColumnName(jt, i)
	}
	return out
}

func orTerms(e qexpr) []qexpr {
	if e == nil {
		return nil
	}
	if b, ok := e.(*qbin); ok && b.op == "OR" {
		return append(orTerms(b.left), orTerms(b.right)...)
	}
	return []qexpr{e}
}

func (db *DB) buildOrPlan(q *selectQuery, tab *Table) *indexPlan {
	terms := orTerms(q.where)
	if len(terms) < 2 || len(terms) == len(andTerms(q.where)) {
		return nil
	}
	var subs []*indexPlan
	for _, term := range terms {
		subQ := *q
		subQ.where = term
		sp, err := db.chooseIndex(&subQ, tab)
		if err != nil || sp == nil || sp.idx == nil || len(sp.intersect) > 0 || len(sp.or) > 0 {
			return nil
		}
		if len(sp.prefix) == 0 && sp.rangeCol < 0 {
			return nil
		}
		subs = append(subs, sp)
	}
	if len(subs) == 0 {
		return nil
	}
	return &indexPlan{idx: subs[0].idx, or: subs}
}

// indexPlanScanFunc adapts an index plan to the scan interface the grouped and
// row projection paths use.
func indexPlanScanFunc(db *DB, q *selectQuery, plan *indexPlan) scanFunc {
	return func(tab *Table, fn func(int64, []Value) error) error {
		rows, err := db.scanIndexPlan(q, tab, plan)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := fn(r.rowid, r.vals); err != nil {
				return err
			}
		}
		return nil
	}
}

// minMaxIndexInfo reports the shape and index of a query whose whole select
// list is one min(col) or max(col) over an indexed column.
func (db *DB) minMaxIndexInfo(q *selectQuery, tab *Table) (string, *Index, bool) {
	if tab == nil || tab.RootPage == 0 || q.distinct || len(q.group) > 0 || q.having != nil ||
		q.hasWindow() || q.where != nil || len(q.items) != 1 {
		return "", nil, false
	}
	agg, ok := q.items[0].expr.(*aggExpr)
	if !ok || (agg.name != "min" && agg.name != "max") || agg.star || agg.distinct ||
		agg.filter != nil || len(agg.order) > 0 || agg.arg2 != nil || agg.sep != nil {
		return "", nil, false
	}
	col, ok := agg.arg.(*qcol)
	if !ok || col.idx < 0 {
		return "", nil, false
	}
	if col.idx == -1 || col.idx == tab.RowidAlias || col.idx >= len(tab.Columns) && isRowidName(col.name) {
		// The rowid edge lives in the table b-tree itself.
		return agg.name, nil, true
	}
	if len(q.from) > 0 && (q.from[0].indexedBy != "" || q.from[0].notIndexed) {
		return "", nil, false
	}
	indexes, err := db.indexes()
	if err != nil {
		return "", nil, false
	}
	for _, idx := range indexes {
		if !idx.Supported || foldName(idx.Table) != foldName(tab.Name) {
			continue
		}
		if err := idx.resolve(tab); err != nil || len(idx.cols) == 0 || idx.HasExpr || idx.Partial {
			continue
		}
		if idx.cols[0] == col.idx {
			return agg.name, idx, true
		}
	}
	return "", nil, false
}

// minMaxIndexValue answers such a query from the first or last index entry.
func (db *DB) minMaxIndexValue(q *selectQuery, tab *Table) (Value, []string, bool, error) {
	name, idx, ok := db.minMaxIndexInfo(q, tab)
	if !ok {
		return Value{}, nil, false, nil
	}
	names := []string{selectColumnName(q, q.items[0])}
	if idx == nil {
		cur, err := db.NewTableCursor(tab.RootPage)
		if err != nil {
			return Value{}, nil, false, err
		}
		cur.rev = name == "max"
		rowid, _, err := cur.Next()
		if err == io.EOF {
			return Null(), names, true, nil
		}
		if err != nil {
			return Value{}, nil, false, err
		}
		return Int(rowid), names, true, nil
	}
	cur, err := db.NewIndexCursorForIndex(idx)
	if err != nil {
		return Value{}, nil, false, err
	}
	cur.rev = name == "max"
	payload, err := cur.Next()
	if err == io.EOF {
		return Null(), names, true, nil
	}
	if err != nil {
		return Value{}, nil, false, err
	}
	vals, err := DecodeRecord(payload)
	if err != nil {
		return Value{}, nil, false, err
	}
	if len(vals) == 0 {
		return Null(), names, true, nil
	}
	return vals[0], names, true, nil
}

// pointEligible reports whether the index column at pos can be sought one
// value at a time: ascending and with the default collation, so the seek order
// is the index order.
func pointEligible(idx *Index, pos int) bool {
	if pos < 0 || pos >= len(idx.cols) {
		return false
	}
	if descAt(idx.Desc, pos) {
		return false
	}
	coll := collAt(idx.Collations, pos)
	return coll == "" || coll == "BINARY"
}
