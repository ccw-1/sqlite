package sqlite

import (
	"errors"
	"sort"
)

// rawProgram is the small compiled projection a plain scan can execute without
// evaluating an expression tree per row. indices are record columns in sorted
// order; ops maps each output column to a position in that list, or to the
// rowid when rowid[i] is set.
type rawProgram struct {
	indices []int
	ops     []int
	rowid   []bool
	exprs   []qexpr
	aliases []int
	filter  *rawFilter
}

func compileRawProgram(tab *Table, items []qexpr) *rawProgram {
	slots := tab.RecordSlots()
	if len(slots) != len(tab.Columns) {
		return nil
	}
	for i, col := range slots {
		if col != i {
			return nil
		}
	}
	ops := make([]int, len(items))
	rowid := make([]bool, len(items))
	want := map[int]bool{}
	simple := true
	for i, e := range items {
		c, ok := e.(*qcol)
		if !ok {
			simple = false
			break
		}
		if c.idx == -1 || c.idx == tab.RowidAlias {
			ops[i] = -1
			rowid[i] = true
			continue
		}
		if c.idx < 0 || c.idx >= len(tab.Columns) {
			return nil
		}
		if tab.Columns[c.idx].Generated != "" && !tab.Columns[c.idx].Stored {
			return nil
		}
		ops[i] = c.idx
		want[c.idx] = true
	}
	if simple {
		indices := make([]int, 0, len(want))
		for col := range want {
			indices = append(indices, col)
		}
		sort.Ints(indices)
		pos := make(map[int]int, len(indices))
		for i, col := range indices {
			pos[col] = i
		}
		for i := range ops {
			if !rowid[i] {
				ops[i] = pos[ops[i]]
			}
		}
		return &rawProgram{indices: indices, ops: ops, rowid: rowid}
	}
	// Expression projection: decode the referenced columns into a full-width
	// value slice and evaluate the expression tree.
	want = map[int]bool{}
	var aliases []int
	ok := true
	for _, e := range items {
		walkExpr(e, func(n qexpr) {
			c, is := n.(*qcol)
			if !is {
				return
			}
			if c.idx == -1 {
				return
			}
			if c.idx < 0 || c.idx >= len(tab.Columns) {
				ok = false
				return
			}
			if c.idx == tab.RowidAlias {
				aliases = append(aliases, c.idx)
				return
			}
			if tab.Columns[c.idx].Generated != "" && !tab.Columns[c.idx].Stored {
				ok = false
				return
			}
			want[c.idx] = true
		})
	}
	if !ok {
		return nil
	}
	indices := make([]int, 0, len(want))
	for col := range want {
		indices = append(indices, col)
	}
	sort.Ints(indices)
	p := &rawProgram{indices: indices, exprs: items, aliases: aliases}
	if len(items) == 1 {
		p.filter = compileRawFilter(tab, items[0], indices)
	}
	return p
}

var errRawProgramFallback = errors.New("sqlite: raw program fallback")

// evalRawProgram evaluates a one-value program against an encoded record. The
// caller supplies reusable value buffers and gets them back for the next row.
func evalRawProgram(p *rawProgram, tab *Table, rowid int64, rec []byte, valBuf, exprVals []Value) (Value, []Value, []Value, error) {
	vals, count, err := DecodeRecordIndices(valBuf, rec, p.indices)
	if err != nil {
		return Value{}, valBuf, exprVals, err
	}
	if count != len(tab.RecordSlots()) || len(vals) != len(p.indices) {
		return Value{}, valBuf, exprVals, errRawProgramFallback
	}
	if p.filter != nil {
		return evalRawFilter(p.filter, vals, rowid), vals[:0], exprVals, nil
	}
	if p.exprs != nil {
		if cap(exprVals) < len(tab.Columns) {
			exprVals = make([]Value, len(tab.Columns))
		}
		exprVals = exprVals[:len(tab.Columns)]
		for i, col := range p.indices {
			exprVals[col] = vals[i]
		}
		for _, col := range p.aliases {
			exprVals[col] = Int(rowid)
		}
		v, err := p.exprs[0].eval(rowid, exprVals)
		return v, vals[:0], exprVals, err
	}
	if len(p.ops) != 1 {
		return Value{}, valBuf, exprVals, errRawProgramFallback
	}
	if p.rowid[0] {
		return Int(rowid), vals[:0], exprVals, nil
	}
	return vals[p.ops[0]], vals[:0], exprVals, nil
}

// evalRawProgramAll evaluates every value of a program against one record.
func evalRawProgramAll(p *rawProgram, tab *Table, rowid int64, rec []byte, valBuf, exprVals, out []Value) ([]Value, []Value, []Value, []Value, error) {
	vals, count, err := DecodeRecordIndices(valBuf, rec, p.indices)
	if err != nil {
		return nil, valBuf, exprVals, out, err
	}
	if count != len(tab.RecordSlots()) || len(vals) != len(p.indices) {
		return nil, valBuf, exprVals, out, errRawProgramFallback
	}
	out = out[:0]
	if p.filter != nil {
		out = append(out, evalRawFilter(p.filter, vals, rowid))
		return out, vals[:0], exprVals, out, nil
	}
	if p.exprs != nil {
		if cap(exprVals) < len(tab.Columns) {
			exprVals = make([]Value, len(tab.Columns))
		}
		exprVals = exprVals[:len(tab.Columns)]
		for i, col := range p.indices {
			exprVals[col] = vals[i]
		}
		for _, col := range p.aliases {
			exprVals[col] = Int(rowid)
		}
		for _, e := range p.exprs {
			v, err := e.eval(rowid, exprVals)
			if err != nil {
				return nil, vals[:0], exprVals, out, err
			}
			out = append(out, v)
		}
		return out, vals[:0], exprVals, out, nil
	}
	for i, pos := range p.ops {
		if p.rowid[i] {
			out = append(out, Int(rowid))
		} else {
			out = append(out, vals[pos])
		}
	}
	return out, vals[:0], exprVals, out, nil
}

// rawFilter is a small compiled predicate for the common shape a scan filters
// on: column/literal comparisons joined by AND, OR and NOT. It avoids the
// interface dispatch of the general expression tree for each row.
type rawFilter struct {
	indices []int
	root    *rawFilterNode
}

type rawFilterNode struct {
	kind          uint8 // 1 comparison, 2 AND, 3 OR, 4 NOT, 5 IS NULL, 6 IS BOOL, 7 LIKE/GLOB
	cmp           binKind
	col           int // position in rawFilter.indices, or -1 for the rowid
	colB          int // second column for a column/column comparison
	hasColB       bool
	colC          int // third column for BETWEEN column bounds
	hasColC       bool
	affA          affinity
	affB          affinity
	affA2         affinity
	affC          affinity
	lit           Value
	litC          Value
	litLeft       bool
	flag          bool
	glob          bool
	not           bool
	caseSensitive bool
	escape        byte
	pattern       string
	list          []Value
	affs          []affinity
	left          *rawFilterNode
	right         *rawFilterNode
}

func compileRawFilter(tab *Table, e qexpr, indices []int) *rawFilter {
	pos := make(map[int]int, len(indices))
	for i, col := range indices {
		pos[col] = i
	}
	root := compileRawFilterNode(tab, e, pos)
	if root == nil {
		return nil
	}
	return &rawFilter{indices: indices, root: root}
}

func compileRawFilterNode(tab *Table, e qexpr, pos map[int]int) *rawFilterNode {
	switch x := e.(type) {
	case *inExpr:
		if len(x.list) == 0 {
			return nil
		}
		col, _, isCol, ok := rawFilterOperand(tab, x.left, pos)
		if !ok || !isCol {
			return nil
		}
		if coll := exprCollation(x.left); coll != "" && coll != "BINARY" {
			return nil
		}
		list := make([]Value, len(x.list))
		affs := make([]affinity, len(x.list))
		for i, item := range x.list {
			lit, ok := item.(*qlit)
			if !ok {
				return nil
			}
			cmpAff := affNone
			if i < len(x.cmps) {
				cmpAff = x.cmps[i]
			}
			v := lit.v
			if cmpAff != affNone {
				if x.leftAff != cmpAff {
					affs[i] = cmpAff
				}
				if exprAffinity(item, nil) != cmpAff {
					v = applyAffinityValue(v, cmpAff)
				}
			}
			list[i] = v
		}
		return &rawFilterNode{kind: 8, col: col, flag: x.not, list: list, affs: affs}
	case *qlike:
		col, _, isCol, ok := rawFilterOperand(tab, x.left, pos)
		if !ok || !isCol {
			return nil
		}
		pat, ok := x.pattern.(*qlit)
		if !ok || pat.v.Kind == KindNull {
			return nil
		}
		n := &rawFilterNode{kind: 7, col: col, glob: x.glob, not: x.not,
			caseSensitive: x.caseSensitive, pattern: valueString(pat.v)}
		if x.escape != nil {
			esc, ok := x.escape.(*qlit)
			if !ok || esc.v.Kind == KindNull {
				return nil
			}
			if s := valueString(esc.v); s != "" {
				n.escape = s[0]
			}
		}
		return n
	case *qisnull:
		col, _, isCol, ok := rawFilterOperand(tab, x.e, pos)
		if !ok || !isCol {
			return nil
		}
		return &rawFilterNode{kind: 5, col: col, flag: x.not}
	case *qisbool:
		col, _, isCol, ok := rawFilterOperand(tab, x.e, pos)
		if !ok || !isCol {
			return nil
		}
		return &rawFilterNode{kind: 6, col: col, flag: x.want}
	case *qbetween:
		col, _, isCol, ok := rawFilterOperand(tab, x.left, pos)
		if !ok || !isCol {
			return nil
		}
		if coll := exprCollation(x.left); coll != "" && coll != "BINARY" {
			return nil
		}
		lo, loIsLit := x.lo.(*qlit)
		hi, hiIsLit := x.hi.(*qlit)
		if loIsLit && hiIsLit && lo.v.Kind != KindNull && hi.v.Kind != KindNull {
			loNode := &rawFilterNode{kind: 1, cmp: binGe, col: col, lit: lo.v}
			hiNode := &rawFilterNode{kind: 1, cmp: binLe, col: col, lit: hi.v}
			if x.cmpLo != affNone {
				if x.leftAff != x.cmpLo {
					return nil
				}
				if x.loAff != x.cmpLo {
					loNode.lit = applyAffinityValue(loNode.lit, x.cmpLo)
				}
			}
			if x.cmpHi != affNone {
				if x.leftAff != x.cmpHi {
					return nil
				}
				if x.hiAff != x.cmpHi {
					hiNode.lit = applyAffinityValue(hiNode.lit, x.cmpHi)
				}
			}
			if x.not {
				loNode.cmp = binLt
				hiNode.cmp = binGt
				return &rawFilterNode{kind: 3, left: loNode, right: hiNode}
			}
			return &rawFilterNode{kind: 2, left: loNode, right: hiNode}
		}
		loCol, loLit, loIsCol, ok := rawFilterOperand(tab, x.lo, pos)
		if !ok {
			return nil
		}
		hiCol, hiLit, hiIsCol, ok := rawFilterOperand(tab, x.hi, pos)
		if !ok {
			return nil
		}
		if !loIsCol && loLit.Kind == KindNull || !hiIsCol && hiLit.Kind == KindNull {
			return nil
		}
		n := &rawFilterNode{kind: 9, col: col, flag: x.not}
		if loIsCol {
			n.hasColB = true
			n.colB = loCol
		} else {
			n.lit = loLit
		}
		if hiIsCol {
			n.hasColC = true
			n.colC = hiCol
		} else {
			n.litC = hiLit
		}
		if x.cmpLo != affNone {
			if x.leftAff != x.cmpLo {
				n.affA = x.cmpLo
			}
			if loIsCol {
				if x.loAff != x.cmpLo {
					n.affB = x.cmpLo
				}
			} else if x.loAff != x.cmpLo {
				n.lit = applyAffinityValue(n.lit, x.cmpLo)
			}
		}
		if x.cmpHi != affNone {
			if x.leftAff != x.cmpHi {
				n.affA2 = x.cmpHi
			}
			if hiIsCol {
				if x.hiAff != x.cmpHi {
					n.affC = x.cmpHi
				}
			} else if x.hiAff != x.cmpHi {
				n.litC = applyAffinityValue(n.litC, x.cmpHi)
			}
		}
		return n
	case *qnot:
		child := compileRawFilterNode(tab, x.e, pos)
		if child == nil {
			return nil
		}
		return &rawFilterNode{kind: 4, left: child}
	case *qbin:
		kind := x.kind
		if kind == binUnknown {
			kind = binKindOf(x.op)
		}
		if kind == binAnd || kind == binOr {
			left := compileRawFilterNode(tab, x.left, pos)
			if left == nil {
				return nil
			}
			right := compileRawFilterNode(tab, x.right, pos)
			if right == nil {
				return nil
			}
			k := uint8(2)
			if kind == binOr {
				k = 3
			}
			return &rawFilterNode{kind: k, left: left, right: right}
		}
		if kind != binEq && kind != binNe && kind != binLt && kind != binLe && kind != binGt && kind != binGe &&
			kind != binIs && kind != binIsNot && kind != binIsDistinct && kind != binIsNotDistinct {
			return nil
		}
		if coll := x.collation(); coll != "" && coll != "BINARY" {
			return nil
		}
		leftCol, leftLit, leftIsCol, ok := rawFilterOperand(tab, x.left, pos)
		if !ok {
			return nil
		}
		rightCol, rightLit, rightIsCol, ok := rawFilterOperand(tab, x.right, pos)
		if !ok {
			return nil
		}
		if leftIsCol && rightIsCol {
			n := &rawFilterNode{kind: 1, cmp: kind, col: leftCol, colB: rightCol, hasColB: true}
			if x.cmpAff != affNone {
				if x.leftAff != x.cmpAff {
					n.affA = x.cmpAff
				}
				if x.rightAff != x.cmpAff {
					n.affB = x.cmpAff
				}
			}
			return n
		}
		if leftIsCol == rightIsCol {
			return nil
		}
		n := &rawFilterNode{kind: 1, cmp: kind}
		if leftIsCol {
			n.col = leftCol
			n.lit = rightLit
		} else {
			n.col = rightCol
			n.lit = leftLit
			n.litLeft = true
		}
		if x.cmpAff != affNone {
			colAff, litAff := x.leftAff, x.rightAff
			if !leftIsCol {
				colAff, litAff = litAff, colAff
			}
			if colAff != x.cmpAff {
				return nil
			}
			if litAff != x.cmpAff {
				n.lit = applyAffinityValue(n.lit, x.cmpAff)
			}
		}
		return n
	}
	return nil
}

// rawFilterOperand returns either a column position or a literal. The boolean
// reports which one it is.
func rawFilterOperand(tab *Table, e qexpr, pos map[int]int) (int, Value, bool, bool) {
	switch x := e.(type) {
	case *qcol:
		if x.idx == -1 || x.idx == tab.RowidAlias {
			return -1, Value{}, true, true
		}
		p, ok := pos[x.idx]
		if !ok {
			return 0, Value{}, false, false
		}
		return p, Value{}, true, true
	case *qlit:
		return 0, x.v, false, true
	}
	return 0, Value{}, false, false
}

func evalRawFilter(f *rawFilter, vals []Value, rowid int64) Value {
	return evalRawFilterNode(f.root, vals, rowid)
}

func evalRawFilterNode(n *rawFilterNode, vals []Value, rowid int64) Value {
	switch n.kind {
	case 2:
		a := evalRawFilterNode(n.left, vals, rowid)
		if a.Kind != KindNull && !truth(a) {
			return Int(0)
		}
		b := evalRawFilterNode(n.right, vals, rowid)
		if b.Kind != KindNull && !truth(b) || a.Kind == KindNull && b.Kind != KindNull && !truth(b) {
			return Int(0)
		}
		if a.Kind == KindNull || b.Kind == KindNull {
			return Null()
		}
		return Int(1)
	case 3:
		a := evalRawFilterNode(n.left, vals, rowid)
		if a.Kind != KindNull && truth(a) {
			return Int(1)
		}
		b := evalRawFilterNode(n.right, vals, rowid)
		if b.Kind != KindNull && truth(b) {
			return Int(1)
		}
		if a.Kind == KindNull || b.Kind == KindNull {
			return Null()
		}
		return Int(0)
	case 4:
		a := evalRawFilterNode(n.left, vals, rowid)
		if a.Kind == KindNull {
			return Null()
		}
		return boolValue(!truth(a))
	case 5:
		v := Int(rowid)
		if n.col >= 0 {
			v = vals[n.col]
		}
		isNull := v.Kind == KindNull
		if n.flag {
			isNull = !isNull
		}
		return boolValue(isNull)
	case 6:
		v := Int(rowid)
		if n.col >= 0 {
			v = vals[n.col]
		}
		return boolValue(v.Kind != KindNull && truth(v) == n.flag)
	case 7:
		v := Int(rowid)
		if n.col >= 0 {
			v = vals[n.col]
		}
		if v.Kind == KindNull {
			return Null()
		}
		ok := globMatchLikeCase(valueString(v), n.pattern, n.escape, n.glob, n.caseSensitive)
		if n.not {
			ok = !ok
		}
		return boolValue(ok)
	case 8:
		v := Int(rowid)
		if n.col >= 0 {
			v = vals[n.col]
		}
		if v.Kind == KindNull {
			return Null()
		}
		sawNull := false
		for i, item := range n.list {
			if item.Kind == KindNull {
				sawNull = true
				continue
			}
			lv := v
			if n.affs[i] != affNone {
				lv = applyAffinityValue(lv, n.affs[i])
			}
			equal := false
			if lv.Kind == KindInt && item.Kind == KindInt {
				equal = lv.Int == item.Int
			} else {
				equal = compareValues(lv, item) == 0
			}
			if equal {
				return boolValue(!n.flag)
			}
		}
		if sawNull {
			return Null()
		}
		return boolValue(n.flag)
	case 9:
		lv := Int(rowid)
		if n.col >= 0 {
			lv = vals[n.col]
		}
		lo := n.lit
		if n.hasColB {
			lo = Int(rowid)
			if n.colB >= 0 {
				lo = vals[n.colB]
			}
		}
		hi := n.litC
		if n.hasColC {
			hi = Int(rowid)
			if n.colC >= 0 {
				hi = vals[n.colC]
			}
		}
		if lv.Kind == KindNull || lo.Kind == KindNull || hi.Kind == KindNull {
			return Null()
		}
		lower := lv
		upper := lv
		if n.affA != affNone {
			lower = applyAffinityValue(lower, n.affA)
		}
		if n.affA2 != affNone {
			upper = applyAffinityValue(upper, n.affA2)
		}
		if n.affB != affNone {
			lo = applyAffinityValue(lo, n.affB)
		}
		if n.affC != affNone {
			hi = applyAffinityValue(hi, n.affC)
		}
		ok := compareValues(lower, lo) >= 0 && compareValues(upper, hi) <= 0
		if n.flag {
			ok = !ok
		}
		return boolValue(ok)
	}
	col := Int(rowid)
	if n.col >= 0 {
		col = vals[n.col]
	}
	a, b := col, n.lit
	if n.hasColB {
		b = Int(rowid)
		if n.colB >= 0 {
			b = vals[n.colB]
		}
		if n.affA != affNone {
			a = applyAffinityValue(a, n.affA)
		}
		if n.affB != affNone {
			b = applyAffinityValue(b, n.affB)
		}
	} else if n.litLeft {
		a, b = b, a
	}
	if n.cmp == binIsDistinct || n.cmp == binIsNotDistinct {
		distinct := false
		if a.Kind == KindNull || b.Kind == KindNull {
			distinct = a.Kind != b.Kind
		} else {
			distinct = compareValues(a, b) != 0
		}
		if n.cmp == binIsNotDistinct {
			distinct = !distinct
		}
		return boolValue(distinct)
	}
	if n.cmp == binIs || n.cmp == binIsNot {
		same := false
		if a.Kind == KindNull || b.Kind == KindNull {
			same = a.Kind == b.Kind
		} else {
			same = compareValues(a, b) == 0
		}
		if n.cmp == binIsNot {
			same = !same
		}
		return boolValue(same)
	}
	if a.Kind == KindNull || b.Kind == KindNull {
		return Null()
	}
	if a.Kind == KindInt && b.Kind == KindInt {
		switch n.cmp {
		case binEq:
			return boolValue(a.Int == b.Int)
		case binNe:
			return boolValue(a.Int != b.Int)
		case binLt:
			return boolValue(a.Int < b.Int)
		case binLe:
			return boolValue(a.Int <= b.Int)
		case binGt:
			return boolValue(a.Int > b.Int)
		case binGe:
			return boolValue(a.Int >= b.Int)
		}
	}
	c := compareValues(a, b)
	switch n.cmp {
	case binEq:
		return boolValue(c == 0)
	case binNe:
		return boolValue(c != 0)
	case binLt:
		return boolValue(c < 0)
	case binLe:
		return boolValue(c <= 0)
	case binGt:
		return boolValue(c > 0)
	case binGe:
		return boolValue(c >= 0)
	}
	return Null()
}
