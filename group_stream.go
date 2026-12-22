package sqlite

import (
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"
)

type concatItem struct {
	Text string
	Sep  string
	Keys []Value
}

// aggKind names the aggregate an aggState accumulates, decided once from its name so
// the per-row step switches on a small integer instead of comparing strings.
type aggKind uint8

const (
	aggOther aggKind = iota
	aggCountStar
	aggCount
	aggSum
	aggMinMax
	aggPercentile
	aggDecimalSum
	aggJSONArray
	aggJSONObject
	aggConcat
)

func aggKindOf(spec *aggExpr) aggKind {
	if spec.star {
		return aggCountStar
	}
	switch spec.name {
	case "count":
		return aggCount
	case "sum", "total", "avg":
		return aggSum
	case "min", "max":
		return aggMinMax
	case "median", "percentile", "percentile_cont", "percentile_disc":
		return aggPercentile
	case "decimal_sum":
		return aggDecimalSum
	case "json_group_array", "jsonb_group_array":
		return aggJSONArray
	case "json_group_object", "jsonb_group_object":
		return aggJSONObject
	case "group_concat", "string_agg":
		return aggConcat
	}
	return aggOther
}

type aggState struct {
	spec      *aggExpr
	kind      aggKind
	kindSet   bool
	count     int64
	n         int64
	sumI      int64
	sumF      float64
	allInt    bool
	best      Value
	hasBest   bool
	concat    string
	hasConcat bool
	leadSep   string
	items     []concatItem
	jsonVals  []Value
	jsonKeys  []Value
	decSum    *big.Rat
	decScale  int
	user      UserAggregate
	userFac   UserAggregateFactory
	userSet   bool
	userOK    bool
	seen      map[string]bool
	pct       *percentileAcc
}

func (a *aggState) step(rowid int64, vals []Value) error {
	if !a.kindSet {
		a.kindSet = true
		a.kind = aggKindOf(a.spec)
	}
	if a.spec.filter != nil {
		ok, err := a.spec.filter.eval(rowid, vals)
		if err != nil {
			return err
		}
		if !truth(ok) {
			return nil
		}
	}
	if a.kind == aggCountStar {
		a.count++
		return nil
	}
	v, err := a.spec.arg.eval(rowid, vals)
	if err != nil {
		return err
	}
	// The user aggregate lookup is a map lookup, so it is done once per state.
	if !a.userSet {
		a.userSet = true
		if a.spec.db != nil {
			a.userFac, a.userOK = a.spec.db.lookupAggregate(a.spec.name, 1)
		}
	}
	isUser := a.userOK
	if v.Kind == KindNull && !isUser && a.kind != aggJSONArray {
		return nil
	}
	if a.spec.distinct {
		if a.seen == nil {
			a.seen = make(map[string]bool)
		}
		key := groupKey([]Value{v})
		if a.seen[key] {
			return nil
		}
		a.seen[key] = true
	}
	if isUser {
		if a.user == nil {
			a.user = a.userFac()
		}
		args := []Value{v}
		if a.spec.arg2 != nil {
			v2, err := a.spec.arg2.eval(rowid, vals)
			if err != nil {
				return err
			}
			args = append(args, v2)
		}
		return a.user.Step(args)
	}
	switch a.kind {
	case aggCount:
		a.n++
	case aggSum:
		a.n++
		if v.Kind == KindInt {
			a.sumI += v.Int
			a.sumF += float64(v.Int)
		} else {
			a.allInt = false
			f, err := valueFloat(v)
			if err != nil {
				return err
			}
			a.sumF += f
		}
	case aggMinMax:
		if !a.hasBest {
			a.best = v
			a.hasBest = true
		} else {
			c := compareCollated(v, a.best, exprCollation(a.spec.arg))
			if a.spec.name == "min" && c < 0 || a.spec.name == "max" && c > 0 {
				a.best = v
			}
		}
	case aggPercentile:
		if a.pct == nil {
			a.pct = newPercentileAcc(a.spec.name)
		}
		var fv Value
		hasFrac := a.spec.arg2 != nil
		if hasFrac {
			var err error
			fv, err = a.spec.arg2.eval(rowid, vals)
			if err != nil {
				return err
			}
		}
		return a.pct.step(v, fv, hasFrac)
	case aggDecimalSum:
		d, ok := parseDecValue(v, true)
		if ok {
			if a.decSum == nil {
				a.decSum = new(big.Rat)
			}
			a.decSum.Add(a.decSum, d.r)
			if d.scale > a.decScale {
				a.decScale = d.scale
			}
		}
	case aggJSONArray:
		a.jsonVals = append(a.jsonVals, v)
	case aggJSONObject:
		if a.spec.arg2 == nil {
			return fmt.Errorf("%w: json_group_object needs two arguments", ErrSyntax)
		}
		kv, err := a.spec.arg2.eval(rowid, vals)
		if err != nil {
			return err
		}
		a.jsonKeys = append(a.jsonKeys, v)
		a.jsonVals = append(a.jsonVals, kv)
	case aggConcat:
		sep := ","
		if a.spec.sep != nil {
			sv, err := a.spec.sep.eval(rowid, vals)
			if err != nil {
				return err
			}
			if sv.Kind != KindNull {
				sep = funcBytesText(sv)
			} else {
				sep = ""
			}
		}
		if len(a.spec.order) > 0 {
			item := concatItem{Text: funcBytesText(v), Sep: sep}
			for _, o := range a.spec.order {
				kv, err := o.expr.eval(rowid, vals)
				if err != nil {
					return err
				}
				item.Keys = append(item.Keys, kv)
			}
			a.items = append(a.items, item)
			a.hasConcat = true
			return nil
		}
		if !a.hasConcat {
			a.leadSep = sep
			a.hasConcat = true
		} else {
			a.concat += sep
		}
		a.concat += funcBytesText(v)
	}
	return nil
}

func (a *aggState) value() Value {
	if !a.userSet {
		a.userSet = true
		if a.spec.db != nil {
			a.userFac, a.userOK = a.spec.db.lookupAggregate(a.spec.name, 1)
		}
	}
	if a.userOK {
		{
			u := a.user
			if u == nil {
				u = a.userFac()
			}
			v, err := u.Final()
			if err != nil {
				return Null()
			}
			return v
		}
	}
	switch a.spec.name {
	case "count":
		if a.spec.star {
			return Int(a.count)
		}
		return Int(a.n)
	case "sum":
		if a.n == 0 {
			return Null()
		}
		if a.allInt {
			return Int(a.sumI)
		}
		return Float(a.sumF)
	case "total":
		return Float(a.sumF)
	case "median", "percentile", "percentile_cont", "percentile_disc":
		if a.pct == nil {
			return Null()
		}
		return a.pct.value()
	case "decimal_sum":
		if a.decSum == nil {
			return Null()
		}
		return Text(formatDecScaled(a.decSum, a.decScale))
	case "avg":
		if a.n == 0 {
			return Null()
		}
		return Float(a.sumF / float64(a.n))
	case "min", "max":
		if !a.hasBest {
			return Null()
		}
		return a.best
	case "json_group_array":
		return Text(jsonGroupArray(a.jsonVals))
	case "jsonb_group_array":
		return jsonBFromText(jsonGroupArray(a.jsonVals))
	case "json_group_object":
		return Text(jsonGroupObject(a.jsonKeys, a.jsonVals))
	case "jsonb_group_object":
		return jsonBFromText(jsonGroupObject(a.jsonKeys, a.jsonVals))
	case "group_concat", "string_agg":
		if !a.hasConcat {
			return Null()
		}
		if len(a.spec.order) > 0 {
			sort.SliceStable(a.items, func(i, j int) bool {
				for n, o := range a.spec.order {
					if n >= len(a.items[i].Keys) || n >= len(a.items[j].Keys) {
						continue
					}
					c := compareOrderTerm(o, a.items[i].Keys[n], a.items[j].Keys[n])
					if c != 0 {
						return c < 0
					}
				}
				return false
			})
			var b strings.Builder
			for i, item := range a.items {
				if i > 0 {
					b.WriteString(item.Sep)
				}
				b.WriteString(item.Text)
			}
			return Text(b.String())
		}
		return Text(a.concat)
	}
	return Null()
}

type groupBuilder struct {
	q      *selectQuery
	db     *DB
	specs  []*aggExpr
	groups []*groupData
	byKey  map[string]*groupData
	// byInt groups rows by a single integer key, which is the common shape
	// (GROUP BY one column or one integer expression). It skips the encoded string key
	// and the allocations that go with it: with a binary collation the C library groups
	// those rows the same way, and an integral real joins the integer group it equals.
	byInt map[int64]*groupData
	// keyBuf is reused for the generic key path, so a row does not allocate a value slice.
	keyBuf     []Value
	single     *groupData
	spill      *groupSpill
	rawSpill   *rawGroupSpill
	rawRows    []groupRow
	rawMode    bool
	spillLimit int
	corrEval   func([]Value) ([]Value, error)
}

func newGroupBuilder(q *selectQuery, db *DB, corrEval func([]Value) ([]Value, error)) *groupBuilder {
	b := &groupBuilder{q: q, db: db, byKey: make(map[string]*groupData), spillLimit: db.groupSpillGroups, corrEval: corrEval}
	if len(q.group) == 1 {
		// A single key with a binary collation can be grouped by its integer value.
		colls := groupCollations(q.group)
		if len(colls) == 0 || colls[0] == "" || strings.EqualFold(colls[0], "BINARY") {
			b.byInt = make(map[int64]*groupData)
		}
	}
	seen := make(map[*aggExpr]bool)
	for _, it := range q.items {
		collectAggs(it.expr, seen, &b.specs)
	}
	collectAggs(q.having, seen, &b.specs)
	for _, o := range q.order {
		collectAggs(o.expr, seen, &b.specs)
	}
	if len(q.group) > 0 && corrEval == nil {
		for _, spec := range b.specs {
			if spec.distinct || spec.db != nil && spec.db.hasAggregate(spec.name) {
				b.rawMode = true
				break
			}
		}
	}
	if len(q.group) == 0 {
		b.single = b.newGroup(nil)
		b.groups = append(b.groups, b.single)
	}
	return b
}

// addEncoded groups a row by the encoded string key of its key values, which is the path
// for a key that is not a single integer.
func (b *groupBuilder) addEncoded(row groupRow) (*groupData, error) {
	if cap(b.keyBuf) < len(b.q.group) {
		b.keyBuf = make([]Value, len(b.q.group))
	}
	keyVals := b.keyBuf[:len(b.q.group)]
	for i, e := range b.q.group {
		v, err := e.eval(row.rowid, row.vals)
		if err != nil {
			return nil, err
		}
		keyVals[i] = v
	}
	keyVals = normalizedKey(keyVals, groupCollations(b.q.group))
	key := groupKey(keyVals)
	g := b.byKey[key]
	if g == nil {
		g = b.newGroup(append([]Value(nil), keyVals...))
		b.byKey[key] = g
		b.groups = append(b.groups, g)
	}
	return g, nil
}

// groupIntKey reports whether a key value belongs in the integer-key map, and its key. An
// integral real joins the integer group it equals, which is what the encoded key does.
func groupIntKey(v Value) (int64, bool) {
	switch v.Kind {
	case KindInt:
		return v.Int, true
	case KindFloat:
		if v.Float != math.Trunc(v.Float) || v.Float < math.MinInt64 || v.Float > math.MaxInt64 {
			return 0, false
		}
		return int64(v.Float), true
	}
	return 0, false
}

func (b *groupBuilder) newGroup(key []Value) *groupData {
	g := &groupData{key: key, accs: make(map[*aggExpr]*aggState), agg: make(map[*aggExpr]Value)}
	for _, s := range b.specs {
		g.accs[s] = &aggState{spec: s, allInt: true}
	}
	return g
}

func (b *groupBuilder) add(row groupRow) error {
	if b.rawMode {
		key, err := b.rowKey(row)
		if err != nil {
			return err
		}
		if b.rawSpill != nil {
			return b.rawSpill.write(key, row.rowid, row.vals)
		}
		row.vals = append([]Value(nil), row.vals...)
		b.rawRows = append(b.rawRows, row)
		if b.spillLimit > 0 && len(b.rawRows) >= b.spillLimit {
			s, err := newRawGroupSpill(64, b.db.tempStoreDir)
			if err != nil {
				return err
			}
			for _, rr := range b.rawRows {
				k, err := b.rowKey(rr)
				if err != nil {
					s.close()
					return err
				}
				if err := s.write(k, rr.rowid, rr.vals); err != nil {
					s.close()
					return err
				}
			}
			b.rawRows = nil
			b.rawSpill = s
		}
		return nil
	}
	g := b.single
	if len(b.q.group) > 0 {
		if b.byInt != nil {
			v, err := b.q.group[0].eval(row.rowid, row.vals)
			if err != nil {
				return err
			}
			if k, ok := groupIntKey(v); ok {
				g = b.byInt[k]
				if g == nil {
					g = b.newGroup([]Value{Int(k)})
					b.byInt[k] = g
					b.groups = append(b.groups, g)
				}
			} else {
				g, err = b.addEncoded(row)
				if err != nil {
					return err
				}
			}
		} else {
			var err error
			g, err = b.addEncoded(row)
			if err != nil {
				return err
			}
		}
	}
	if b.corrEval != nil {
		if !g.corrSet {
			extra, err := b.corrEval(row.vals)
			if err != nil {
				return err
			}
			g.corrVals = extra
			g.corrSet = true
		}
		row.vals = append(append([]Value(nil), row.vals...), g.corrVals...)
	}
	if g.first == nil {
		first := row
		first.vals = append([]Value(nil), row.vals...)
		g.first = &first
	}
	if g.accList == nil {
		g.accList = make([]*aggState, len(b.specs))
		for i, s := range b.specs {
			g.accList[i] = g.accs[s]
		}
	}
	for _, a := range g.accList {
		if err := a.step(row.rowid, row.vals); err != nil {
			return err
		}
	}
	if b.spillLimit > 0 && len(b.q.group) > 0 && len(b.groups) >= b.spillLimit {
		return b.spillAll()
	}
	return nil
}

func (b *groupBuilder) rowKey(row groupRow) (string, error) {
	keyVals := make([]Value, len(b.q.group))
	for i, e := range b.q.group {
		v, err := e.eval(row.rowid, row.vals)
		if err != nil {
			return "", err
		}
		keyVals[i] = v
	}
	keyVals = normalizedKey(keyVals, groupCollations(b.q.group))
	return groupKey(keyVals), nil
}

func (b *groupBuilder) finishRawGroups() ([]*groupData, error) {
	byKey := make(map[string]*groupData)
	var groups []*groupData
	process := func(rr rawGroupRow) error {
		key, err := b.rowKey(groupRow{rowid: rr.Rowid, vals: rr.Vals})
		if err != nil {
			return err
		}
		g := byKey[key]
		if g == nil {
			keyVals := make([]Value, len(b.q.group))
			for i, e := range b.q.group {
				v, err := e.eval(rr.Rowid, rr.Vals)
				if err != nil {
					return err
				}
				keyVals[i] = v
			}
			keyVals = normalizedKey(keyVals, groupCollations(b.q.group))
			g = &groupData{key: keyVals, accs: make(map[*aggExpr]*aggState), agg: make(map[*aggExpr]Value)}
			for _, spec := range b.specs {
				g.accs[spec] = &aggState{spec: spec, allInt: true}
			}
			byKey[key] = g
			groups = append(groups, g)
		}
		if g.first == nil {
			first := groupRow{rowid: rr.Rowid, vals: append([]Value(nil), rr.Vals...)}
			g.first = &first
		}
		for _, spec := range b.specs {
			if err := g.accs[spec].step(rr.Rowid, rr.Vals); err != nil {
				return err
			}
		}
		return nil
	}
	if b.rawSpill == nil {
		for _, rr := range b.rawRows {
			if err := process(rawGroupRow{Rowid: rr.rowid, Vals: rr.vals}); err != nil {
				return nil, err
			}
		}
		return groups, nil
	}
	defer b.rawSpill.close()
	for part := 0; part < b.rawSpill.parts; part++ {
		if err := b.rawSpill.each(part, process); err != nil {
			return nil, err
		}
	}
	return groups, nil
}

func (b *groupBuilder) finish() (*Rows, error) {
	groups, err := b.finishGroups()
	if err != nil {
		return nil, err
	}
	return projectGroups(b.q, groups)
}

func (b *groupBuilder) finishGroups() ([]*groupData, error) {
	if b.rawMode {
		groups, err := b.finishRawGroups()
		if err != nil {
			return nil, err
		}
		for _, g := range groups {
			for _, spec := range b.specs {
				g.agg[spec] = g.accs[spec].value()
			}
		}
		return groups, nil
	}
	if b.spill != nil {
		if err := b.spillAll(); err != nil {
			return nil, err
		}
		groups, err := b.spill.merge(b.specs)
		b.spill.close()
		if err != nil {
			return nil, err
		}
		for _, g := range groups {
			for _, s := range b.specs {
				g.agg[s] = g.accs[s].value()
			}
		}
		return groups, nil
	}
	for _, g := range b.groups {
		for _, s := range b.specs {
			g.agg[s] = g.accs[s].value()
		}
	}
	return b.groups, nil
}

func collectAggs(e qexpr, seen map[*aggExpr]bool, out *[]*aggExpr) {
	walkExpr(e, func(n qexpr) {
		if a, ok := n.(*aggExpr); ok && !seen[a] {
			seen[a] = true
			*out = append(*out, a)
		}
	})
}

func projectGroups(q *selectQuery, groups []*groupData) (*Rows, error) {
	cols := make([]string, len(q.items))
	for i, it := range q.items {
		cols[i] = selectColumnName(q, it)
	}
	type projected struct {
		g    *groupData
		vals []Value
	}
	var out []projected
	for _, g := range groups {
		if q.having != nil {
			v, err := evalGroupExpr(q.having, g)
			if err != nil {
				return nil, err
			}
			if !truth(v) {
				continue
			}
		}
		row := make([]Value, len(q.items))
		for i, it := range q.items {
			v, err := evalGroupExpr(it.expr, g)
			if err != nil {
				return nil, err
			}
			row[i] = v
		}
		out = append(out, projected{g: g, vals: row})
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
				a, _ := evalGroupExpr(o.expr, out[i].g)
				b, _ := evalGroupExpr(o.expr, out[j].g)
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
