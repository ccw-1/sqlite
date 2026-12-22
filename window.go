package sqlite

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
)

type windowRow struct {
	rowid int64
	vals  []Value
}

func queryWindow(q *selectQuery, tab *Table, scan scanFunc) (*Rows, error) {
	if len(q.from) > 1 || len(q.corr) > 0 || len(q.group) > 0 || q.having != nil || q.hasAggregate() {
		return nil, fmt.Errorf("%w: window query shape", ErrUnsupported)
	}
	var rows []windowRow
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
		rows = append(rows, windowRow{rowid: rowid, vals: append([]Value(nil), vals...)})
		return nil
	}); err != nil {
		return nil, err
	}
	return projectWindowRows(q, rows)
}

func windowOuterJoin(from []fromItem) bool { return false }

func (db *DB) queryWindowJoin(q *selectQuery, ts []joinTable) (*Rows, error) {
	if len(q.corr) > 0 {
		return nil, fmt.Errorf("%w: window over correlated join", ErrUnsupported)
	}
	if len(ts) == 2 && (q.from[1].right || q.from[1].full) {
		return db.queryWindowOuter2(q, ts)
	}
	if len(ts) > 2 && joinHasOuter(q.from) {
		return db.queryWindowOuterGeneral(q, ts)
	}
	db.prepareFTSAux(q, ts)
	var rows []windowRow
	var walk func(level int, flat []Value) error
	walk = func(level int, flat []Value) error {
		if level == len(ts) {
			if q.where != nil {
				ok, err := q.where.eval(0, flat)
				if err != nil {
					return err
				}
				if !truth(ok) {
					return nil
				}
			}
			rows = append(rows, windowRow{vals: append([]Value(nil), flat...)})
			return nil
		}
		jt := ts[level]
		matched := false
		emit := func(vals []Value) error {
			row := append(append([]Value(nil), flat...), vals...)
			if q.from[level].on != nil {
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
		if jt.tab == nil {
			for _, vals := range jt.rows {
				if err := emit(vals); err != nil {
					return err
				}
			}
		} else {
			if err := db.scanTable(jt.tab, func(rowid int64, vals []Value) error {
				vals = append([]Value(nil), vals...)
				if jt.tab.RowidAlias >= 0 && jt.tab.RowidAlias < len(vals) {
					vals[jt.tab.RowidAlias] = Int(rowid)
				}
				return emit(vals)
			}); err != nil {
				return err
			}
		}
		if q.from[level].left && !matched {
			row := append([]Value(nil), flat...)
			n := len(jt.names) + len(jt.extra)
			if jt.tab != nil {
				n = len(jt.tab.Columns) + len(jt.extra)
			}
			for i := 0; i < n; i++ {
				row = append(row, Null())
			}
			return walk(level+1, row)
		}
		return nil
	}
	if err := walk(0, nil); err != nil {
		return nil, err
	}
	return projectWindowRows(q, rows)
}

func projectWindowRows(q *selectQuery, rows []windowRow) (*Rows, error) {
	values := make(map[*windowExpr][]Value)
	for _, it := range q.items {
		we, ok := it.expr.(*windowExpr)
		if !ok {
			continue
		}
		vals, err := evalWindow(we, rows)
		if err != nil {
			return nil, err
		}
		values[we] = vals
	}
	cols := make([]string, len(q.items))
	for i, it := range q.items {
		cols[i] = selectColumnName(q, it)
	}
	data := make([][]Value, len(rows))
	sources := make([][]Value, len(rows))
	for ri := range rows {
		sources[ri] = rows[ri].vals
		vals := make([]Value, len(q.items))
		for i, it := range q.items {
			if we, ok := it.expr.(*windowExpr); ok {
				vals[i] = values[we][ri]
			} else {
				v, err := it.expr.eval(rows[ri].rowid, rows[ri].vals)
				if err != nil {
					return nil, err
				}
				vals[i] = v
			}
		}
		data[ri] = vals
	}
	if q.distinct {
		seen := make(map[string]bool, len(data))
		kept := data[:0]
		keptSrc := sources[:0]
		colls := selectCollations(q.items)
		for i, row := range data {
			k := dedupeKey(row, colls)
			if seen[k] {
				continue
			}
			seen[k] = true
			kept = append(kept, row)
			keptSrc = append(keptSrc, sources[i])
		}
		data = kept
		sources = keptSrc
	}
	if len(q.order) > 0 {
		order := q.order
		sort.SliceStable(data, func(i, j int) bool {
			for _, o := range order {
				// Order columns are already projected when possible.
				a, err1 := windowOrderValue(o, cols, data[i], sources[i], q.items)
				b, err2 := windowOrderValue(o, cols, data[j], sources[j], q.items)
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

func windowOrderValue(o orderTerm, cols []string, row, source []Value, items []selectItem) (Value, error) {
	if c, ok := o.expr.(*qcol); ok && c.table == "" {
		for i, name := range cols {
			if foldName(name) == foldName(c.name) {
				return row[i], nil
			}
		}
	}
	return o.expr.eval(0, source)
}

func evalWindow(we *windowExpr, rows []windowRow) ([]Value, error) {
	out := make([]Value, len(rows))
	groups := make(map[string][]int)
	order := make([]string, 0)
	for i, r := range rows {
		var key []Value
		for _, p := range we.spec.partition {
			v, err := p.eval(r.rowid, r.vals)
			if err != nil {
				return nil, err
			}
			key = append(key, v)
		}
		k := string(encodeRecord(key))
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], i)
	}
	for _, k := range order {
		idx := groups[k]
		if len(we.spec.order) > 0 {
			sort.SliceStable(idx, func(a, b int) bool {
				ra, rb := rows[idx[a]], rows[idx[b]]
				for _, o := range we.spec.order {
					av, err := o.expr.eval(ra.rowid, ra.vals)
					if err != nil {
						return false
					}
					bv, err := o.expr.eval(rb.rowid, rb.vals)
					if err != nil {
						return false
					}
					c := compareOrderTerm(o, av, bv)
					if c != 0 {
						return c < 0
					}
				}
				return false
			})
		}
		if err := evalWindowGroup(we, rows, idx, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func evalWindowGroup(we *windowExpr, rows []windowRow, idx []int, out []Value) error {
	name := we.name
	switch name {
	case "row_number":
		for i, ri := range idx {
			out[ri] = Int(int64(i + 1))
		}
		return nil
	case "percent_rank", "cume_dist":
		n := len(idx)
		rank, dense := 1, 1
		var prev []Value
		for i, ri := range idx {
			cur, err := windowOrderKey(we, rows[ri])
			if err != nil {
				return err
			}
			if i > 0 && !equalValues(prev, cur) {
				rank = i + 1
				dense++
			}
			_ = dense
			prev = cur
			// The peer group of this row ends just before the next different key.
			end := i + 1
			for end < n {
				k, err := windowOrderKey(we, rows[idx[end]])
				if err != nil {
					return err
				}
				if !equalValues(cur, k) {
					break
				}
				end++
			}
			if name == "percent_rank" {
				if n <= 1 {
					out[ri] = Float(0)
				} else {
					out[ri] = Float(float64(rank-1) / float64(n-1))
				}
			} else {
				out[ri] = Float(float64(end) / float64(n))
			}
		}
		return nil
	case "ntile":
		if len(we.args) != 1 {
			return fmt.Errorf("%w: ntile arity", ErrSyntax)
		}
		buckets := 1
		if v, err := we.args[0].eval(rows[idx[0]].rowid, rows[idx[0]].vals); err == nil && v.Kind == KindInt {
			buckets = int(v.Int)
		}
		if buckets < 1 {
			return fmt.Errorf("%w: ntile needs a positive argument", ErrConstraint)
		}
		total := len(idx)
		small := total / buckets
		big := total % buckets
		for i, ri := range idx {
			b := 1
			if small == 0 {
				b = i + 1
			} else if i < big*(small+1) {
				b = i/(small+1) + 1
			} else {
				b = big + (i-big*(small+1))/small + 1
			}
			out[ri] = Int(int64(b))
		}
		return nil
	case "rank", "dense_rank":
		rank, dense := 1, 1
		var prev []Value
		for i, ri := range idx {
			cur, err := windowOrderKey(we, rows[ri])
			if err != nil {
				return err
			}
			if i > 0 && !equalValues(prev, cur) {
				rank = i + 1
				dense++
			}
			if name == "rank" {
				out[ri] = Int(int64(rank))
			} else {
				out[ri] = Int(int64(dense))
			}
			prev = cur
		}
		return nil
	}
	if name == "lag" || name == "lead" {
		if len(we.args) < 1 || len(we.args) > 3 {
			return fmt.Errorf("%w: %s arity", ErrSyntax, name)
		}
		off := 1
		if len(we.args) >= 2 {
			v, err := we.args[1].eval(rows[idx[0]].rowid, rows[idx[0]].vals)
			if err != nil {
				return err
			}
			if v.Kind == KindInt {
				off = int(v.Int)
			}
		}
		for i, ri := range idx {
			target := i - off
			if name == "lead" {
				target = i + off
			}
			if target >= 0 && target < len(idx) {
				v, err := we.args[0].eval(rows[idx[target]].rowid, rows[idx[target]].vals)
				if err != nil {
					return err
				}
				out[ri] = v
			} else if len(we.args) == 3 {
				v, err := we.args[2].eval(rows[ri].rowid, rows[ri].vals)
				if err != nil {
					return err
				}
				out[ri] = v
			} else {
				out[ri] = Null()
			}
		}
		return nil
	}
	if name == "first_value" || name == "last_value" || name == "nth_value" {
		if we.spec.frame != nil {
			n := 1
			if name == "nth_value" {
				v, err := we.args[1].eval(rows[idx[0]].rowid, rows[idx[0]].vals)
				if err != nil {
					return err
				}
				if v.Kind == KindInt {
					n = int(v.Int)
				}
			}
			for i, ri := range idx {
				frame := windowFrameIndexes(we, rows, idx, i)
				start, end := 0, len(frame)-1
				pos := start
				switch name {
				case "last_value":
					pos = end
				case "nth_value":
					pos = start + n - 1
				}
				if pos < start || pos > end || pos < 0 || pos >= len(frame) {
					out[ri] = Null()
					continue
				}
				v, err := we.args[0].eval(rows[frame[pos]].rowid, rows[frame[pos]].vals)
				if err != nil {
					return err
				}
				out[ri] = v
			}
			return nil
		}
		if len(we.args) == 0 || (name == "nth_value" && len(we.args) < 2) {
			return fmt.Errorf("%w: %s arity", ErrSyntax, name)
		}
		n := 1
		if name == "nth_value" {
			v, err := we.args[1].eval(rows[idx[0]].rowid, rows[idx[0]].vals)
			if err != nil {
				return err
			}
			if v.Kind == KindInt {
				n = int(v.Int)
			}
			if n < 1 {
				for _, ri := range idx {
					out[ri] = Null()
				}
				return nil
			}
		}
		for end := 0; end < len(idx); {
			start := end
			var key []Value
			if len(we.spec.order) > 0 {
				var err error
				key, err = windowOrderKey(we, rows[idx[end]])
				if err != nil {
					return err
				}
			}
			for end < len(idx) {
				if len(we.spec.order) > 0 {
					k, err := windowOrderKey(we, rows[idx[end]])
					if err != nil {
						return err
					}
					if !equalValues(key, k) {
						break
					}
				}
				end++
			}
			for i := start; i < end; i++ {
				pos := 0
				switch name {
				case "last_value":
					pos = end - 1
				case "nth_value":
					if i < n-1 {
						out[idx[i]] = Null()
						continue
					}
					pos = n - 1
				}
				if pos >= 0 && pos < len(idx) {
					v, err := we.args[0].eval(rows[idx[pos]].rowid, rows[idx[pos]].vals)
					if err != nil {
						return err
					}
					out[idx[i]] = v
				} else {
					out[idx[i]] = Null()
				}
			}
			if len(we.spec.order) == 0 {
				break
			}
		}
		return nil
	}
	if !isWindowAggregate(name) {
		return fmt.Errorf("%w: window function %s", ErrUnsupported, name)
	}
	if we.spec.frame != nil {
		for i, ri := range idx {
			frame := windowFrameIndexes(we, rows, idx, i)
			v, err := aggregateWindow(we, rows, frame)
			if err != nil {
				return err
			}
			out[ri] = v
		}
		return nil
	}
	if len(we.spec.order) == 0 {
		v, err := aggregateWindow(we, rows, idx)
		if err != nil {
			return err
		}
		for _, ri := range idx {
			out[ri] = v
		}
		return nil
	}
	// Default RANGE frame: each peer group sees everything through itself.
	for end := 0; end < len(idx); {
		start := end
		key, err := windowOrderKey(we, rows[idx[end]])
		if err != nil {
			return err
		}
		for end < len(idx) {
			k, err := windowOrderKey(we, rows[idx[end]])
			if err != nil {
				return err
			}
			if !equalValues(key, k) {
				break
			}
			end++
		}
		v, err := aggregateWindow(we, rows, idx[:end])
		if err != nil {
			return err
		}
		for i := start; i < end; i++ {
			out[idx[i]] = v
		}
	}
	return nil
}

func windowOrderKey(we *windowExpr, r windowRow) ([]Value, error) {
	var key []Value
	for _, o := range we.spec.order {
		v, err := o.expr.eval(r.rowid, r.vals)
		if err != nil {
			return nil, err
		}
		key = append(key, v)
	}
	return key, nil
}

func isWindowAggregate(name string) bool {
	switch name {
	case "count", "sum", "avg", "min", "max", "total", "decimal_sum", "group_concat", "string_agg", "json_group_array", "json_group_object", "jsonb_group_array", "jsonb_group_object",
		"median", "percentile", "percentile_cont", "percentile_disc":
		return true
	}
	return userAggregateName(name)
}

func aggregateWindow(we *windowExpr, rows []windowRow, idx []int) (Value, error) {
	if we.filter != nil {
		kept := make([]int, 0, len(idx))
		for _, ri := range idx {
			ok, err := we.filter.eval(rows[ri].rowid, rows[ri].vals)
			if err != nil {
				return Value{}, err
			}
			if truth(ok) {
				kept = append(kept, ri)
			}
		}
		idx = kept
	}
	var vals []Value
	if len(we.args) > 0 {
		vals = make([]Value, 0, len(idx))
		for _, ri := range idx {
			v, err := we.args[0].eval(rows[ri].rowid, rows[ri].vals)
			if err != nil {
				return Value{}, err
			}
			vals = append(vals, v)
		}
	}
	if we.db != nil {
		if factory, ok := we.db.lookupAggregate(we.name, 1); ok {
			u := factory()
			for _, v := range vals {
				if err := u.Step([]Value{v}); err != nil {
					return Value{}, err
				}
			}
			return u.Final()
		}
	}
	switch we.name {
	case "count":
		if we.star {
			return Int(int64(len(idx))), nil
		}
		n := int64(0)
		for _, v := range vals {
			if v.Kind != KindNull {
				n++
			}
		}
		return Int(n), nil
	case "json_group_array", "jsonb_group_array":
		vals := make([]Value, 0, len(idx))
		for _, ri := range idx {
			v, err := we.args[0].eval(rows[ri].rowid, rows[ri].vals)
			if err != nil {
				return Value{}, err
			}
			vals = append(vals, v)
		}
		if we.name == "jsonb_group_array" {
			return jsonBFromText(jsonGroupArray(vals)), nil
		}
		return Text(jsonGroupArray(vals)), nil
	case "json_group_object", "jsonb_group_object":
		if len(we.args) < 2 {
			return Value{}, fmt.Errorf("%w: json_group_object needs two arguments", ErrSyntax)
		}
		keys := make([]Value, 0, len(idx))
		vals := make([]Value, 0, len(idx))
		for _, ri := range idx {
			k, err := we.args[0].eval(rows[ri].rowid, rows[ri].vals)
			if err != nil {
				return Value{}, err
			}
			if k.Kind == KindNull {
				continue
			}
			v, err := we.args[1].eval(rows[ri].rowid, rows[ri].vals)
			if err != nil {
				return Value{}, err
			}
			keys = append(keys, k)
			vals = append(vals, v)
		}
		if we.name == "jsonb_group_object" {
			return jsonBFromText(jsonGroupObject(keys, vals)), nil
		}
		return Text(jsonGroupObject(keys, vals)), nil
	case "group_concat", "string_agg":
		var b strings.Builder
		has := false
		for n, ri := range idx {
			v := vals[n]
			if v.Kind == KindNull {
				continue
			}
			if has {
				sep := ","
				if len(we.args) > 1 {
					sv, err := we.args[1].eval(rows[ri].rowid, rows[ri].vals)
					if err != nil {
						return Value{}, err
					}
					if sv.Kind != KindNull {
						sep = funcBytesText(sv)
					} else {
						sep = ""
					}
				}
				b.WriteString(sep)
			}
			b.WriteString(funcBytesText(v))
			has = true
		}
		if !has {
			return Null(), nil
		}
		return Text(b.String()), nil
	case "sum", "total", "avg":
		var sum float64
		n := 0
		allInt := true
		var isum int64
		for _, v := range vals {
			if v.Kind == KindNull {
				continue
			}
			n++
			if v.Kind == KindInt && allInt {
				isum += v.Int
			} else {
				allInt = false
			}
			f, err := valueFloat(v)
			if err != nil {
				return Value{}, err
			}
			sum += f
		}
		if we.name == "avg" {
			if n == 0 {
				return Null(), nil
			}
			return Float(sum / float64(n)), nil
		}
		if we.name == "total" {
			return Float(sum), nil
		}
		if n == 0 {
			return Null(), nil
		}
		if allInt {
			return Int(isum), nil
		}
		return Float(sum), nil
	case "median", "percentile", "percentile_cont", "percentile_disc":
		acc := newPercentileAcc(we.name)
		for _, ri := range idx {
			v, err := we.args[0].eval(rows[ri].rowid, rows[ri].vals)
			if err != nil {
				return Value{}, err
			}
			var fv Value
			hasFrac := len(we.args) > 1
			if hasFrac {
				fv, err = we.args[1].eval(rows[ri].rowid, rows[ri].vals)
				if err != nil {
					return Value{}, err
				}
			}
			if err := acc.step(v, fv, hasFrac); err != nil {
				return Value{}, err
			}
		}
		return acc.value(), nil
	case "decimal_sum":
		var sum *big.Rat
		scale := 0
		for _, v := range vals {
			d, ok := parseDecValue(v, true)
			if !ok {
				continue
			}
			if sum == nil {
				sum = new(big.Rat)
			}
			sum.Add(sum, d.r)
			if d.scale > scale {
				scale = d.scale
			}
		}
		if sum == nil {
			return Null(), nil
		}
		return Text(formatDecScaled(sum, scale)), nil
	case "min", "max":
		var best Value
		have := false
		for _, v := range vals {
			if v.Kind == KindNull {
				continue
			}
			if !have || (we.name == "min" && compareValues(v, best) < 0) || (we.name == "max" && compareValues(v, best) > 0) {
				best = v
				have = true
			}
		}
		if !have {
			return Null(), nil
		}
		return best, nil
	}
	return Value{}, fmt.Errorf("%w: window aggregate %s", ErrUnsupported, we.name)
}

func windowFramePositions(we *windowExpr, rows []windowRow, idx []int, pos int) (int, int) {
	fr := we.spec.frame
	if fr == nil {
		return pos, pos
	}
	if fr.mode == "ROWS" {
		return windowFrameRange(fr, pos, len(idx))
	}
	if fr.mode == "GROUPS" {
		starts, ends := windowPeerGroups(we, rows, idx)
		g := 0
		for g < len(starts) && pos > ends[g] {
			g++
		}
		boundStart := func(b windowFrameBound) int {
			switch b.kind {
			case 3:
				return 0
			case 0:
				return starts[g]
			case 1:
				if g-b.off < 0 {
					return 0
				}
				return starts[g-b.off]
			case 2:
				if g+b.off >= len(starts) {
					return len(idx)
				}
				return starts[g+b.off]
			case 4:
				return starts[len(starts)-1]
			}
			return starts[g]
		}
		boundEnd := func(b windowFrameBound) int {
			switch b.kind {
			case 3:
				return ends[0]
			case 0:
				return ends[g]
			case 1:
				if g-b.off < 0 {
					return -1
				}
				return ends[g-b.off]
			case 2:
				if g+b.off >= len(ends) {
					return len(idx) - 1
				}
				return ends[g+b.off]
			case 4:
				return len(idx) - 1
			}
			return ends[g]
		}
		start, end := boundStart(fr.start), boundEnd(fr.end)
		if start < 0 {
			start = 0
		}
		if end >= len(idx) {
			end = len(idx) - 1
		}
		if start >= len(idx) || end < start {
			return 0, -1
		}
		return start, end
	}
	if fr.mode != "RANGE" {
		return windowFrameRange(fr, pos, len(idx))
	}
	start, end := 0, len(idx)-1
	peerStart, peerEnd := pos, pos
	if len(we.spec.order) > 0 {
		key, err := windowOrderKey(we, rows[idx[pos]])
		if err == nil {
			for peerStart > 0 {
				k, err := windowOrderKey(we, rows[idx[peerStart-1]])
				if err != nil || !equalValues(k, key) {
					break
				}
				peerStart--
			}
			for peerEnd+1 < len(idx) {
				k, err := windowOrderKey(we, rows[idx[peerEnd+1]])
				if err != nil || !equalValues(k, key) {
					break
				}
				peerEnd++
			}
		}
	}
	curKey, curOK := rangeKey(we, rows, idx[pos])
	desc := len(we.spec.order) > 0 && we.spec.order[0].desc
	rangeStart := func(kind, off int) int {
		if curOK {
			thr := curKey
			if desc {
				if kind == 1 {
					thr = curKey + float64(off)
				} else {
					thr = curKey - float64(off)
				}
			} else if kind == 1 {
				thr = curKey - float64(off)
			} else {
				thr = curKey + float64(off)
			}
			for j := 0; j < len(idx); j++ {
				k, ok := rangeKey(we, rows, idx[j])
				if !ok {
					continue
				}
				c := k - thr
				if desc {
					c = -c
				}
				if c >= 0 {
					return j
				}
			}
			return len(idx)
		}
		return peerStart
	}
	rangeEnd := func(kind, off int) int {
		if curOK {
			thr := curKey
			if desc {
				if kind == 1 {
					thr = curKey + float64(off)
				} else {
					thr = curKey - float64(off)
				}
			} else if kind == 1 {
				thr = curKey - float64(off)
			} else {
				thr = curKey + float64(off)
			}
			for j := len(idx) - 1; j >= 0; j-- {
				k, ok := rangeKey(we, rows, idx[j])
				if !ok {
					continue
				}
				c := k - thr
				if desc {
					c = -c
				}
				if c <= 0 {
					return j
				}
			}
			return -1
		}
		return peerEnd
	}
	setStart := func(b windowFrameBound) int {
		switch b.kind {
		case 3:
			return 0
		case 0:
			return peerStart
		case 4:
			return len(idx) - 1
		case 1, 2:
			return rangeStart(b.kind, b.off)
		}
		return pos
	}
	setEnd := func(b windowFrameBound) int {
		switch b.kind {
		case 0:
			return peerEnd
		case 4:
			return len(idx) - 1
		case 3:
			return 0
		case 1, 2:
			return rangeEnd(b.kind, b.off)
		}
		return pos
	}
	start = setStart(fr.start)
	end = setEnd(fr.end)
	if start < 0 {
		start = 0
	}
	if end >= len(idx) {
		end = len(idx) - 1
	}
	if start >= len(idx) || end < start {
		return 0, -1
	}
	return start, end
}

func windowFrameRange(fr *windowFrame, pos, n int) (int, int) {
	if n == 0 {
		return 0, -1
	}
	bound := func(b windowFrameBound, isEnd bool) int {
		switch b.kind {
		case 0:
			return pos
		case 1:
			return pos - b.off
		case 2:
			return pos + b.off
		case 3:
			return 0
		case 4:
			return n - 1
		}
		return pos
	}
	start := bound(fr.start, false)
	end := bound(fr.end, true)
	if start < 0 {
		start = 0
	}
	if end >= n {
		end = n - 1
	}
	if start >= n {
		start = n
	}
	if end < start {
		return 0, -1
	}
	return start, end
}

func rangeKey(we *windowExpr, rows []windowRow, i int) (float64, bool) {
	if len(we.spec.order) == 0 {
		return 0, false
	}
	v, err := we.spec.order[0].expr.eval(rows[i].rowid, rows[i].vals)
	if err != nil || v.Kind == KindNull {
		return 0, false
	}
	f, err := valueFloat(v)
	if err != nil {
		return 0, false
	}
	return f, true
}

func windowPeerGroups(we *windowExpr, rows []windowRow, idx []int) ([]int, []int) {
	if len(idx) == 0 {
		return nil, nil
	}
	if len(we.spec.order) == 0 {
		return []int{0}, []int{len(idx) - 1}
	}
	var starts, ends []int
	start := 0
	var prev []Value
	for i, ri := range idx {
		key, err := windowOrderKey(we, rows[ri])
		if err != nil {
			key = nil
		}
		if i > 0 && !equalValues(prev, key) {
			starts = append(starts, start)
			ends = append(ends, i-1)
			start = i
		}
		prev = key
	}
	starts = append(starts, start)
	ends = append(ends, len(idx)-1)
	return starts, ends
}

func windowFrameIndexes(we *windowExpr, rows []windowRow, idx []int, pos int) []int {
	start, end := windowFramePositions(we, rows, idx, pos)
	if start > end {
		return nil
	}
	frame := idx[start : end+1]
	ex := ""
	if we.spec.frame != nil {
		ex = we.spec.frame.exclude
	}
	if ex == "" || ex == "NO OTHERS" {
		return frame
	}
	peerStart, peerEnd := pos, pos
	if len(we.spec.order) > 0 {
		key, err := windowOrderKey(we, rows[idx[pos]])
		if err == nil {
			for peerStart > 0 {
				k, err := windowOrderKey(we, rows[idx[peerStart-1]])
				if err != nil || !equalValues(k, key) {
					break
				}
				peerStart--
			}
			for peerEnd+1 < len(idx) {
				k, err := windowOrderKey(we, rows[idx[peerEnd+1]])
				if err != nil || !equalValues(k, key) {
					break
				}
				peerEnd++
			}
		}
	}
	out := make([]int, 0, len(frame))
	for j := start; j <= end; j++ {
		switch ex {
		case "CURRENT":
			if j == pos {
				continue
			}
		case "GROUP":
			if j >= peerStart && j <= peerEnd {
				continue
			}
		case "TIES":
			if j >= peerStart && j <= peerEnd && j != pos {
				continue
			}
		}
		out = append(out, idx[j])
	}
	return out
}

func windowJoinTableWidth(jt *joinTable) int {
	if jt.tab != nil {
		return len(jt.tab.Columns) + len(jt.extra)
	}
	return len(jt.names) + len(jt.extra)
}

func (db *DB) windowJoinRows(jt *joinTable) ([][]Value, error) {
	if jt.tab == nil {
		return jt.rows, nil
	}
	var rows [][]Value
	err := db.scanTable(jt.tab, func(rowid int64, vals []Value) error {
		vals = append([]Value(nil), vals...)
		if jt.tab.RowidAlias >= 0 && jt.tab.RowidAlias < len(vals) {
			vals[jt.tab.RowidAlias] = Int(rowid)
		}
		rows = append(rows, vals)
		return nil
	})
	return rows, err
}

func (db *DB) queryWindowOuter2(q *selectQuery, ts []joinTable) (*Rows, error) {
	leftRows, err := db.windowJoinRows(&ts[0])
	if err != nil {
		return nil, err
	}
	rightRows, err := db.windowJoinRows(&ts[1])
	if err != nil {
		return nil, err
	}
	rightWidth := windowJoinTableWidth(&ts[1])
	leftWidth := windowJoinTableWidth(&ts[0])
	var rows []windowRow
	add := func(flat []Value) error {
		if q.where != nil {
			ok, err := q.where.eval(0, flat)
			if err != nil {
				return err
			}
			if !truth(ok) {
				return nil
			}
		}
		rows = append(rows, windowRow{vals: append([]Value(nil), flat...)})
		return nil
	}
	rightMatched := make([]bool, len(rightRows))
	for _, lv := range leftRows {
		matched := false
		for ri, rv := range rightRows {
			flat := append(append([]Value(nil), lv...), rv...)
			if q.from[1].on != nil {
				ok, err := q.from[1].on.eval(0, flat)
				if err != nil {
					return nil, err
				}
				if !truth(ok) {
					continue
				}
			}
			matched = true
			rightMatched[ri] = true
			if err := add(flat); err != nil {
				return nil, err
			}
		}
		if q.from[1].full && !matched {
			flat := append([]Value(nil), lv...)
			for i := 0; i < rightWidth; i++ {
				flat = append(flat, Null())
			}
			if err := add(flat); err != nil {
				return nil, err
			}
		}
	}
	if q.from[1].right || q.from[1].full {
		for ri, rv := range rightRows {
			if rightMatched[ri] {
				continue
			}
			flat := make([]Value, 0, leftWidth+rightWidth)
			for i := 0; i < leftWidth; i++ {
				flat = append(flat, Null())
			}
			flat = append(flat, rv...)
			if err := add(flat); err != nil {
				return nil, err
			}
		}
	}
	return projectWindowRows(q, rows)
}

func (db *DB) queryWindowOuterGeneral(q *selectQuery, ts []joinTable) (*Rows, error) {
	if len(q.corr) > 0 {
		return nil, fmt.Errorf("%w: window over correlated join", ErrUnsupported)
	}
	flat, err := db.outerJoinRows(q, ts)
	if err != nil {
		return nil, err
	}
	var rows []windowRow
	for _, vals := range flat {
		if q.where != nil {
			ok, err := q.where.eval(0, vals)
			if err != nil {
				return nil, err
			}
			if !truth(ok) {
				continue
			}
		}
		rows = append(rows, windowRow{vals: vals})
	}
	return projectWindowRows(q, rows)
}
