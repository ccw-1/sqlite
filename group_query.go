package sqlite

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"
)

type groupRow struct {
	rowid int64
	vals  []Value
}

type groupData struct {
	rows  []groupRow
	first *groupRow
	key   []Value
	accs  map[*aggExpr]*aggState
	// accList is accs in the builder's spec order, so the per-row step loops over a
	// slice instead of looking each accumulator up in the map.
	accList  []*aggState
	agg      map[*aggExpr]Value
	corrVals []Value
	corrSet  bool
}

func (db *DB) queryGroup(q *selectQuery, tab *Table, ts []joinTable) (*Rows, error) {
	return db.queryGroupScan(q, tab, ts, db.scanTable)
}

// queryGroupScan runs a grouped query over a caller supplied scan, which lets a
// write transaction see its uncommitted rows.
func (db *DB) queryGroupScan(q *selectQuery, tab *Table, ts []joinTable, scan scanFunc) (*Rows, error) {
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
	return b.finish()
}

func dedupeRows(rows [][]Value) [][]Value {
	return dedupeRowsColl(rows, nil)
}

func dedupeRowsColl(rows [][]Value, colls []string) [][]Value {
	seen := make(map[string]bool, len(rows))
	out := rows[:0]
	for _, r := range rows {
		k := dedupeKey(r, colls)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, r)
	}
	return out
}

func groupKey(vals []Value) string {
	var b []byte
	for _, v := range vals {
		switch v.Kind {
		case KindNull:
			b = append(b, 0)
		case KindInt:
			b = append(b, 1)
			b = binary.BigEndian.AppendUint64(b, math.Float64bits(float64(v.Int)))
		case KindFloat:
			b = append(b, 1)
			b = binary.BigEndian.AppendUint64(b, math.Float64bits(v.Float))
		case KindText:
			b = append(b, 2)
			b = appendVarint(b, uint64(len(v.Bytes)))
			b = append(b, v.Bytes...)
		case KindBlob:
			b = append(b, 3)
			b = appendVarint(b, uint64(len(v.Bytes)))
			b = append(b, v.Bytes...)
		}
	}
	return string(b)
}

func evalGroupExpr(e qexpr, g *groupData) (Value, error) {
	// A bare aggregate answers from the group's accumulators.
	if a, ok := e.(*aggExpr); ok {
		if v, ok := g.agg[a]; ok {
			return v, nil
		}
		return Null(), nil
	}
	// An aggregate nested inside another operator (||, |, ~, BETWEEN, LIKE) cannot
	// be evaluated as one call: the group's first row is extended with one value per
	// aggregate and the expression is rewritten to read those columns, which reuses
	// the ordinary evaluator instead of adding a second interpreter.
	if exprHasAggregate(e) {
		return evalGroupExprWithAggs(e, g)
	}
	switch x := e.(type) {
	case *qlit:
		return x.v, nil
	case *qcol:
		if g.first == nil {
			return Null(), nil
		}
		r := *g.first
		if x.idx < 0 {
			return Int(r.rowid), nil
		}
		if x.idx < len(r.vals) {
			return r.vals[x.idx], nil
		}
		return Null(), nil
	case *aggExpr:
		if v, ok := g.agg[x]; ok {
			return v, nil
		}
		return Null(), nil
	case *qnot:
		v, err := evalGroupExpr(x.e, g)
		if err != nil {
			return Value{}, err
		}
		if v.Kind == KindNull {
			return Null(), nil
		}
		return boolValue(!truth(v)), nil
	case *qneg:
		v, err := evalGroupExpr(x.e, g)
		if err != nil {
			return Value{}, err
		}
		if v.Kind == KindInt {
			return Int(-v.Int), nil
		}
		if v.Kind == KindFloat {
			return Float(-v.Float), nil
		}
		return Null(), nil
	case *qisnull:
		v, err := evalGroupExpr(x.e, g)
		if err != nil {
			return Value{}, err
		}
		ok := v.Kind == KindNull
		if x.not {
			ok = !ok
		}
		return boolValue(ok), nil
	case *qisbool:
		v, err := evalGroupExpr(x.e, g)
		if err != nil {
			return Value{}, err
		}
		return boolValue(v.Kind != KindNull && truth(v) == x.want), nil
	case *qbin:
		a, err := evalGroupExpr(x.left, g)
		if err != nil {
			return Value{}, err
		}
		if x.op == "AND" && !truth(a) {
			return Int(0), nil
		}
		if x.op == "OR" && truth(a) {
			return Int(1), nil
		}
		b, err := evalGroupExpr(x.right, g)
		if err != nil {
			return Value{}, err
		}
		if x.cmpAff != affNone {
			if x.leftAff != x.cmpAff {
				a = applyAffinityValue(a, x.cmpAff)
			}
			if x.rightAff != x.cmpAff {
				b = applyAffinityValue(b, x.cmpAff)
			}
		}
		coll := exprCollation(x.left)
		if coll == "" {
			coll = exprCollation(x.right)
		}
		return evalBinValuesColl(x.op, a, b, coll)
	case *qarith:
		a, err := evalGroupExpr(x.left, g)
		if err != nil {
			return Value{}, err
		}
		b, err := evalGroupExpr(x.right, g)
		if err != nil {
			return Value{}, err
		}
		return evalArithValues(x.op, a, b)
	case *qcast:
		v, err := evalGroupExpr(x.e, g)
		if err != nil {
			return Value{}, err
		}
		return castValue(v, x.typ), nil
	case *qcollate:
		return evalGroupExpr(x.e, g)
	case *qcase:
		var base Value
		var err error
		if x.base != nil {
			base, err = evalGroupExpr(x.base, g)
			if err != nil {
				return Value{}, err
			}
		}
		for _, w := range x.whens {
			v, err := evalGroupExpr(w.when, g)
			if err != nil {
				return Value{}, err
			}
			match := false
			if x.base != nil {
				match = compareValues(base, v) == 0
			} else {
				match = v.Kind != KindNull && truth(v)
			}
			if match {
				return evalGroupExpr(w.then, g)
			}
		}
		if x.els != nil {
			return evalGroupExpr(x.els, g)
		}
		return Null(), nil
	case *qlike:
		l, err := evalGroupExpr(x.left, g)
		if err != nil {
			return Value{}, err
		}
		pat, err := evalGroupExpr(x.pattern, g)
		if err != nil {
			return Value{}, err
		}
		if l.Kind == KindNull || pat.Kind == KindNull {
			return Null(), nil
		}
		esc := byte(0)
		if x.escape != nil {
			ev, err := evalGroupExpr(x.escape, g)
			if err != nil {
				return Value{}, err
			}
			if ev.Kind == KindNull {
				return Null(), nil
			}
			if t := ev.Text(EncUTF8); t != "" {
				esc = t[0]
			}
		}
		ok := globMatchLikeCase(valueString(l), valueString(pat), esc, x.glob, x.caseSensitive)
		if x.not {
			ok = !ok
		}
		return boolValue(ok), nil
	case *qbetween:
		l, err := evalGroupExpr(x.left, g)
		if err != nil {
			return Value{}, err
		}
		lo, err := evalGroupExpr(x.lo, g)
		if err != nil {
			return Value{}, err
		}
		hi, err := evalGroupExpr(x.hi, g)
		if err != nil {
			return Value{}, err
		}
		if l.Kind == KindNull || lo.Kind == KindNull || hi.Kind == KindNull {
			return Null(), nil
		}
		cl := l
		if x.cmpLo != affNone && x.leftAff != x.cmpLo {
			cl = applyAffinityValue(cl, x.cmpLo)
		}
		if x.cmpLo != affNone && x.loAff != x.cmpLo {
			lo = applyAffinityValue(lo, x.cmpLo)
		}
		ch := l
		if x.cmpHi != affNone && x.leftAff != x.cmpHi {
			ch = applyAffinityValue(ch, x.cmpHi)
		}
		if x.cmpHi != affNone && x.hiAff != x.cmpHi {
			hi = applyAffinityValue(hi, x.cmpHi)
		}
		ok := compareCollated(cl, lo, exprCollation(x.left)) >= 0 && compareCollated(ch, hi, exprCollation(x.left)) <= 0
		if x.not {
			ok = !ok
		}
		return boolValue(ok), nil
	case *funcExpr:
		args := make([]Value, len(x.args))
		for i, a := range x.args {
			v, err := evalGroupExpr(a, g)
			if err != nil {
				return Value{}, err
			}
			args[i] = v
		}
		return evalSimpleFunc(x.name, args)
	case *inExpr:
		l, err := evalGroupExpr(x.left, g)
		if err != nil {
			return Value{}, err
		}
		if l.Kind == KindNull {
			return Null(), nil
		}
		sawNull := false
		for _, item := range x.list {
			if c, ok := item.(*qcol); ok && strings.HasPrefix(c.name, "__corrin_") {
				v, err := evalGroupExpr(c, g)
				if err != nil {
					return Value{}, err
				}
				if v.Kind == KindBlob {
					list, err := DecodeRecord(v.Bytes)
					if err != nil {
						return Value{}, err
					}
					for _, lv := range list {
						if lv.Kind == KindNull {
							sawNull = true
							continue
						}
						if compareCollated(l, lv, exprCollation(x.left)) == 0 {
							return boolValue(!x.not), nil
						}
					}
				}
				continue
			}
			v, err := evalGroupExpr(item, g)
			if err != nil {
				return Value{}, err
			}
			if v.Kind == KindNull {
				sawNull = true
				continue
			}
			if compareCollated(l, v, exprCollation(x.left)) == 0 {
				return boolValue(!x.not), nil
			}
		}
		if sawNull {
			return Null(), nil
		}
		return boolValue(x.not), nil
	}
	if len(g.rows) == 0 {
		return Null(), nil
	}
	return e.eval(g.rows[0].rowid, g.rows[0].vals)
}

// evalGroupExprWithAggs evaluates an expression whose aggregates are nested inside
// other operators.
func evalGroupExprWithAggs(e qexpr, g *groupData) (Value, error) {
	// The aggregate values are keyed by the statement's own nodes, so they are
	// collected from the original expression; the rewrite then works on a copy,
	// because the statement's tree is shared, and pairs the copy's nodes with those
	// values positionally, which cloneExpr preserves.
	var orig []*aggExpr
	collectAggs(e, make(map[*aggExpr]bool), &orig)
	if len(orig) == 0 {
		if len(g.rows) == 0 {
			return Null(), nil
		}
		return e.eval(g.rows[0].rowid, g.rows[0].vals)
	}
	expr := cloneExpr(e)
	var specs []*aggExpr
	collectAggs(expr, make(map[*aggExpr]bool), &specs)
	if len(specs) != len(orig) {
		return Value{}, fmt.Errorf("%w: aggregate %s outside a group", ErrSyntax, orig[0].name)
	}
	rowid := int64(0)
	var vals []Value
	if g.first != nil {
		rowid = g.first.rowid
		vals = append(vals, g.first.vals...)
	} else if len(g.rows) > 0 {
		rowid = g.rows[0].rowid
		vals = append(vals, g.rows[0].vals...)
	}
	base := len(vals)
	slots := make(map[*aggExpr]int, len(specs))
	for i, sp := range specs {
		slots[sp] = base + i
		vals = append(vals, g.agg[orig[i]])
	}
	return replaceAggs(expr, slots).eval(rowid, vals)
}

func evalBinValues(op string, a, b Value) (Value, error) {
	return evalBinValuesColl(op, a, b, "")
}

func evalBinValuesColl(op string, a, b Value, coll string) (Value, error) {
	if op == "AND" {
		if a.Kind != KindNull && !truth(a) || b.Kind != KindNull && !truth(b) {
			return Int(0), nil
		}
		if a.Kind == KindNull || b.Kind == KindNull {
			return Null(), nil
		}
		return Int(1), nil
	}
	if op == "OR" {
		if a.Kind != KindNull && truth(a) || b.Kind != KindNull && truth(b) {
			return Int(1), nil
		}
		if a.Kind == KindNull || b.Kind == KindNull {
			return Null(), nil
		}
		return Int(0), nil
	}
	if op == "IS DISTINCT FROM" || op == "IS NOT DISTINCT FROM" {
		distinct := false
		if a.Kind == KindNull || b.Kind == KindNull {
			distinct = a.Kind != b.Kind
		} else {
			distinct = compareCollated(a, b, coll) != 0
		}
		if op == "IS NOT DISTINCT FROM" {
			distinct = !distinct
		}
		return boolValue(distinct), nil
	}
	if a.Kind == KindNull || b.Kind == KindNull {
		return Null(), nil
	}
	c := compareCollated(a, b, coll)
	var ok bool
	switch op {
	case "=", "==":
		ok = c == 0
	case "!=", "<>":
		ok = c != 0
	case "<":
		ok = c < 0
	case "<=":
		ok = c <= 0
	case ">":
		ok = c > 0
	case ">=":
		ok = c >= 0
	default:
		return Value{}, fmt.Errorf("%w: operator %s", ErrSyntax, op)
	}
	return boolValue(ok), nil
}

func evalArithValues(op string, a, b Value) (Value, error) {
	if a.Kind == KindNull || b.Kind == KindNull {
		return Null(), nil
	}
	a = arithmeticNumber(a)
	b = arithmeticNumber(b)
	if op == "/" || op == "%" {
		bf, _ := valueFloat(b)
		if bf == 0 {
			return Null(), nil
		}
	}
	ai, aInt := arithInt(a)
	bi, bInt := arithInt(b)
	if aInt && bInt {
		switch op {
		case "+":
			return Int(ai + bi), nil
		case "-":
			return Int(ai - bi), nil
		case "*":
			return Int(ai * bi), nil
		case "/":
			return Int(ai / bi), nil
		case "%":
			if bi == 0 {
				return Null(), nil
			}
			return Int(ai % bi), nil
		}
	}
	af, _ := valueFloat(a)
	bf, _ := valueFloat(b)
	switch op {
	case "+":
		return Float(af + bf), nil
	case "-":
		return Float(af - bf), nil
	case "*":
		return Float(af * bf), nil
	case "/":
		return Float(af / bf), nil
	case "%":
		bi64 := int64(bf)
		if bi64 == 0 {
			return Null(), nil
		}
		return Float(float64(int64(af) % bi64)), nil
	}
	return Value{}, fmt.Errorf("%w: arithmetic %s", ErrSyntax, op)
}

func computeAggregate(a *aggExpr, g *groupData) (Value, error) {
	if a.filter != nil {
		rows := make([]groupRow, 0, len(g.rows))
		for _, r := range g.rows {
			ok, err := a.filter.eval(r.rowid, r.vals)
			if err != nil {
				return Value{}, err
			}
			if truth(ok) {
				rows = append(rows, r)
			}
		}
		g = &groupData{rows: rows, first: g.first, key: g.key, accs: g.accs, agg: g.agg, corrVals: g.corrVals, corrSet: g.corrSet}
	}
	if a.distinct && a.arg != nil {
		seen := make(map[string]bool)
		rows := make([]groupRow, 0, len(g.rows))
		for _, r := range g.rows {
			v, err := a.arg.eval(r.rowid, r.vals)
			if err != nil {
				return Value{}, err
			}
			if v.Kind == KindNull {
				continue
			}
			key := groupKey([]Value{v})
			if seen[key] {
				continue
			}
			seen[key] = true
			rows = append(rows, r)
		}
		g = &groupData{rows: rows, first: g.first, key: g.key, accs: g.accs, agg: g.agg, corrVals: g.corrVals, corrSet: g.corrSet}
	}
	name := a.name
	if name == "count" && a.star {
		return Int(int64(len(g.rows))), nil
	}
	if a.arg == nil {
		return Null(), nil
	}
	if a.db != nil {
		if factory, ok := a.db.lookupAggregate(name, 1); ok {
			u := factory()
			for _, r := range g.rows {
				v, err := a.arg.eval(r.rowid, r.vals)
				if err != nil {
					return Value{}, err
				}
				args := []Value{v}
				if a.arg2 != nil {
					v2, err := a.arg2.eval(r.rowid, r.vals)
					if err != nil {
						return Value{}, err
					}
					args = append(args, v2)
				}
				if err := u.Step(args); err != nil {
					return Value{}, err
				}
			}
			return u.Final()
		}
	}
	switch name {
	case "count":
		n := int64(0)
		for _, r := range g.rows {
			v, err := a.arg.eval(r.rowid, r.vals)
			if err != nil {
				return Value{}, err
			}
			if v.Kind != KindNull {
				n++
			}
		}
		return Int(n), nil
	case "sum", "total", "avg":
		var sumF float64
		var sumI int64
		allInt := true
		n := int64(0)
		for _, r := range g.rows {
			v, err := a.arg.eval(r.rowid, r.vals)
			if err != nil {
				return Value{}, err
			}
			if v.Kind == KindNull {
				continue
			}
			n++
			if v.Kind == KindInt {
				sumI += v.Int
				sumF += float64(v.Int)
			} else {
				allInt = false
				f, err := valueFloat(v)
				if err != nil {
					return Value{}, err
				}
				sumF += f
			}
		}
		if name == "total" {
			return Float(sumF), nil
		}
		if n == 0 {
			return Null(), nil
		}
		if name == "avg" {
			return Float(sumF / float64(n)), nil
		}
		if allInt {
			return Int(sumI), nil
		}
		return Float(sumF), nil
	case "json_group_array", "jsonb_group_array":
		vals := make([]Value, 0, len(g.rows))
		for _, r := range g.rows {
			v, err := a.arg.eval(r.rowid, r.vals)
			if err != nil {
				return Value{}, err
			}
			vals = append(vals, v)
		}
		if name == "jsonb_group_array" {
			return jsonBFromText(jsonGroupArray(vals)), nil
		}
		return Text(jsonGroupArray(vals)), nil
	case "json_group_object", "jsonb_group_object":
		keys := make([]Value, 0, len(g.rows))
		vals := make([]Value, 0, len(g.rows))
		for _, r := range g.rows {
			k, err := a.arg.eval(r.rowid, r.vals)
			if err != nil {
				return Value{}, err
			}
			if k.Kind == KindNull {
				continue
			}
			v, err := a.arg2.eval(r.rowid, r.vals)
			if err != nil {
				return Value{}, err
			}
			keys = append(keys, k)
			vals = append(vals, v)
		}
		if name == "jsonb_group_object" {
			return jsonBFromText(jsonGroupObject(keys, vals)), nil
		}
		return Text(jsonGroupObject(keys, vals)), nil
	case "group_concat", "string_agg":
		rows := g.rows
		if len(a.order) > 0 {
			rows = append([]groupRow(nil), g.rows...)
			sort.SliceStable(rows, func(i, j int) bool {
				for _, o := range a.order {
					x, err1 := o.expr.eval(rows[i].rowid, rows[i].vals)
					y, err2 := o.expr.eval(rows[j].rowid, rows[j].vals)
					if err1 != nil || err2 != nil {
						continue
					}
					c := compareOrderTerm(o, x, y)
					if c != 0 {
						return c < 0
					}
				}
				return false
			})
		}
		var b strings.Builder
		has := false
		for _, r := range rows {
			v, err := a.arg.eval(r.rowid, r.vals)
			if err != nil {
				return Value{}, err
			}
			if v.Kind == KindNull {
				continue
			}
			if has {
				sep := ","
				if a.sep != nil {
					sv, err := a.sep.eval(r.rowid, r.vals)
					if err != nil {
						return Value{}, err
					}
					if sv.Kind == KindNull {
						sep = ""
					} else {
						sep = funcBytesText(sv)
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
	case "median", "percentile", "percentile_cont", "percentile_disc":
		acc := newPercentileAcc(a.name)
		for _, r := range g.rows {
			v, err := a.arg.eval(r.rowid, r.vals)
			if err != nil {
				return Value{}, err
			}
			var fv Value
			hasFrac := a.arg2 != nil
			if hasFrac {
				fv, err = a.arg2.eval(r.rowid, r.vals)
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
		for _, r := range g.rows {
			v, err := a.arg.eval(r.rowid, r.vals)
			if err != nil {
				return Value{}, err
			}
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
		has := false
		for _, r := range g.rows {
			v, err := a.arg.eval(r.rowid, r.vals)
			if err != nil {
				return Value{}, err
			}
			if v.Kind == KindNull {
				continue
			}
			if !has {
				best = v
				has = true
				continue
			}
			c := compareCollated(v, best, exprCollation(a.arg))
			if name == "min" && c < 0 || name == "max" && c > 0 {
				best = v
			}
		}
		if !has {
			return Null(), nil
		}
		return best, nil
	}
	return Value{}, fmt.Errorf("%w: aggregate %s", ErrUnsupported, name)
}
