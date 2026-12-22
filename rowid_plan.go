package sqlite

// A compiled rowid bound plan.
//
// Planning a WHERE clause into rowid bounds is a walk over the AND terms with a type
// switch and a parameter evaluation per term. Doing that once per execution is a fifth
// of what a statement that matches no row costs at all
// (BenchmarkUpdateFloor/no-match), because a point statement runs thousands of times
// with the same shape and only the bound parameters change. The shape is therefore
// compiled once and only the values are read per execution.
//
// The compiled plan mirrors rowidTermBounds exactly; TestRowidBoundPlanMatchesInterpreter
// checks the two agree over a matrix of clauses.

// rowidBoundKind is one way a term constrains the rowid.
type rowidBoundKind uint8

const (
	rowidBoundEq rowidBoundKind = iota
	rowidBoundLo
	rowidBoundLoInc
	rowidBoundHi
	rowidBoundHiInc
	rowidBoundBetween
	rowidBoundIn
)

// rowidBoundOp is one compiled term: its kind and the expression that yields its value
// (a literal, a parameter, or a constant expression of both).
type rowidBoundOp struct {
	kind rowidBoundKind
	expr qexpr
	// plain says the operand holds no column reference, which the compiler checked once.
	// Without it every execution re-walked the expression to find that out, which was most
	// of what a bound cost.
	plain bool
	// lo and hi carry a BETWEEN clause's two expressions; list carries an IN list.
	lo   qexpr
	hi   qexpr
	list []qexpr
}

// rowidBoundPlan is the compiled form of the rowid bounds of one WHERE clause.
type rowidBoundPlan struct {
	ops []rowidBoundOp
	// tab is the table the plan was compiled against. The schema catalog hands out one
	// immutable *Table per schema version, so pointer identity is what says whether the
	// plan is still valid; a schema change produces a different object.
	tab  *Table
	name string
	// ok reports whether any term was usable.
	ok bool
}

// compileRowidBounds compiles the AND terms of a WHERE clause against a table. It
// returns nil when the table cannot use rowid bounds at all.
func compileRowidBounds(tab *Table, terms []qexpr) *rowidBoundPlan {
	if tab == nil || tab.WithoutRowid {
		return nil
	}
	pl := &rowidBoundPlan{tab: tab, name: tab.Name}
	for _, term := range terms {
		if op, ok := compileRowidTerm(tab, term); ok {
			pl.ops = append(pl.ops, op)
		}
	}
	pl.ok = len(pl.ops) > 0
	return pl
}

func compileRowidTerm(tab *Table, term qexpr) (rowidBoundOp, bool) {
	switch x := term.(type) {
	case *qbin:
		op := x.op
		col, val := x.left, x.right
		if !isRowidRef(tab, col) {
			if !isRowidRef(tab, x.right) {
				return rowidBoundOp{}, false
			}
			col, val = x.right, x.left
			switch op {
			case "<":
				op = ">"
			case "<=":
				op = ">="
			case ">":
				op = "<"
			case ">=":
				op = "<="
			}
		}
		// A value that is not an integer at execution is not a usable bound, which the
		// evaluator reports, so the compile step only checks the shape.
		if val == nil {
			return rowidBoundOp{}, false
		}
		plain := !hasColumnRef(val)
		switch op {
		case "=", "==":
			return rowidBoundOp{kind: rowidBoundEq, expr: val, plain: plain}, true
		case ">":
			return rowidBoundOp{kind: rowidBoundLo, expr: val, plain: plain}, true
		case ">=":
			return rowidBoundOp{kind: rowidBoundLoInc, expr: val, plain: plain}, true
		case "<":
			return rowidBoundOp{kind: rowidBoundHi, expr: val, plain: plain}, true
		case "<=":
			return rowidBoundOp{kind: rowidBoundHiInc, expr: val, plain: plain}, true
		}
		return rowidBoundOp{}, false
	case *qbetween:
		if x.not || !isRowidRef(tab, x.left) || x.lo == nil || x.hi == nil {
			return rowidBoundOp{}, false
		}
		return rowidBoundOp{kind: rowidBoundBetween, lo: x.lo, hi: x.hi,
			plain: !hasColumnRef(x.lo) && !hasColumnRef(x.hi)}, true
	case *inExpr:
		if x.not || !isRowidRef(tab, x.left) || len(x.list) == 0 {
			return rowidBoundOp{}, false
		}
		plain := true
		for _, item := range x.list {
			if hasColumnRef(item) {
				plain = false
				break
			}
		}
		return rowidBoundOp{kind: rowidBoundIn, list: x.list, plain: plain}, true
	}
	return rowidBoundOp{}, false
}

// evalBound evaluates one bound operand. A plain operand holds no column reference,
// which the compiler established, so it is evaluated directly instead of through
// rowidConstant's tree walk. This is a function rather than a closure: a closure built in
// the loop allocated once per operand per execution.
func evalBound(plain bool, e qexpr) (int64, bool) {
	if !plain {
		return rowidConstant(e)
	}
	v, err := e.eval(0, nil)
	if err != nil {
		return 0, false
	}
	return rowidFromValue(v)
}

// eval reads the bound parameters and folds the compiled terms into a range.
func (pl *rowidBoundPlan) eval() (rowidRangeSpec, bool) {
	var r rowidRangeSpec
	if pl == nil || !pl.ok {
		return r, false
	}
	for _, op := range pl.ops {
		switch op.kind {
		case rowidBoundEq:
			n, ok := evalBound(op.plain, op.expr)
			if !ok {
				continue
			}
			r.applyLo(n, true)
			r.applyHi(n, true)
		case rowidBoundLo:
			if n, ok := evalBound(op.plain, op.expr); ok {
				r.applyLo(n, false)
			}
		case rowidBoundLoInc:
			if n, ok := evalBound(op.plain, op.expr); ok {
				r.applyLo(n, true)
			}
		case rowidBoundHi:
			if n, ok := evalBound(op.plain, op.expr); ok {
				r.applyHi(n, false)
			}
		case rowidBoundHiInc:
			if n, ok := evalBound(op.plain, op.expr); ok {
				r.applyHi(n, true)
			}
		case rowidBoundBetween:
			lo, ok1 := evalBound(op.plain, op.lo)
			hi, ok2 := evalBound(op.plain, op.hi)
			if !ok1 || !ok2 {
				continue
			}
			r.applyLo(lo, true)
			r.applyHi(hi, true)
		case rowidBoundIn:
			lo, hi := int64(1<<63-1), int64(-1<<63)
			found := false
			for _, item := range op.list {
				n, ok := evalBound(op.plain, item)
				if !ok {
					continue
				}
				found = true
				if n < lo {
					lo = n
				}
				if n > hi {
					hi = n
				}
			}
			if found {
				r.applyLo(lo, true)
				r.applyHi(hi, true)
				r.in = true
			}
		}
	}
	return r, r.hasLo || r.hasHi
}
