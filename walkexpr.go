package sqlite

// Every expression walker in the engine is built on exprChildren, so a walker
// cannot miss a node type the parser can produce. A new node type is added here,
// and the constructor matrix test fails until it is: an omission used to make a
// walker silently skip a subexpression, which produced wrong results (a NULL index
// bound, a column order left over from a reordered join, an unbound parameter
// inside MATCH).
//
// exprChildren visits the direct operands of one node in SQL text order, which is
// also the order parameter numbering uses.

// exprChildren calls fn for every direct operand of e.
func exprChildren(e qexpr, fn func(qexpr)) {
	switch x := e.(type) {
	case nil, *qcol, *qlit, *qparam:
		// Leaves.
	case *qbin:
		fn(x.left)
		fn(x.right)
	case *qarith:
		fn(x.left)
		fn(x.right)
	case *qbit:
		fn(x.left)
		fn(x.right)
	case *qconcat:
		fn(x.left)
		fn(x.right)
	case *qneg:
		fn(x.e)
	case *qnot:
		fn(x.e)
	case *qbitnot:
		fn(x.e)
	case *qcast:
		fn(x.e)
	case *qcollate:
		fn(x.e)
	case *qisnull:
		fn(x.e)
	case *qisbool:
		fn(x.e)
	case *qbetween:
		fn(x.left)
		fn(x.lo)
		fn(x.hi)
	case *qlike:
		fn(x.left)
		fn(x.pattern)
		fn(x.escape)
	case *qmatches:
		fn(x.left)
		fn(x.pattern)
	case *qrow:
		for _, it := range x.items {
			fn(it)
		}
	case *inExpr:
		fn(x.left)
		for _, it := range x.list {
			fn(it)
		}
	case *qcase:
		fn(x.base)
		for _, w := range x.whens {
			fn(w.when)
			fn(w.then)
		}
		fn(x.els)
	case *funcExpr:
		for _, a := range x.args {
			fn(a)
		}
	case *aggExpr:
		fn(x.arg)
		fn(x.arg2)
		fn(x.sep)
		fn(x.filter)
		for _, o := range x.order {
			fn(o.expr)
		}
	case *windowExpr:
		for _, a := range x.args {
			fn(a)
		}
		fn(x.filter)
		for _, p := range x.spec.partition {
			fn(p)
		}
		for _, o := range x.spec.order {
			fn(o.expr)
		}
	}
}

// walkExpr visits e and every operand below it, parents before children.
func walkExpr(e qexpr, fn func(qexpr)) {
	if e == nil {
		return
	}
	fn(e)
	exprChildren(e, func(c qexpr) { walkExpr(c, fn) })
}

// mapChildren replaces every direct operand of e with the result of fn, which is
// how a rewriting walker (replaceAggs) stays complete: it only has to say what to
// do with a node, not how to reach its children.
func mapChildren(e qexpr, fn func(qexpr) qexpr) {
	set := func(dst *qexpr) {
		if *dst != nil {
			*dst = fn(*dst)
		}
	}
	switch x := e.(type) {
	case nil, *qcol, *qlit, *qparam:
	case *qbin:
		set(&x.left)
		set(&x.right)
	case *qarith:
		set(&x.left)
		set(&x.right)
	case *qbit:
		set(&x.left)
		set(&x.right)
	case *qconcat:
		set(&x.left)
		set(&x.right)
	case *qneg:
		set(&x.e)
	case *qnot:
		set(&x.e)
	case *qbitnot:
		set(&x.e)
	case *qcast:
		set(&x.e)
	case *qcollate:
		set(&x.e)
	case *qisnull:
		set(&x.e)
	case *qisbool:
		set(&x.e)
	case *qbetween:
		set(&x.left)
		set(&x.lo)
		set(&x.hi)
	case *qlike:
		set(&x.left)
		set(&x.pattern)
		set(&x.escape)
	case *qmatches:
		set(&x.left)
		set(&x.pattern)
	case *qrow:
		for i := range x.items {
			set(&x.items[i])
		}
	case *inExpr:
		set(&x.left)
		for i := range x.list {
			set(&x.list[i])
		}
	case *qcase:
		set(&x.base)
		for i := range x.whens {
			set(&x.whens[i].when)
			set(&x.whens[i].then)
		}
		set(&x.els)
	case *funcExpr:
		for i := range x.args {
			set(&x.args[i])
		}
	case *aggExpr:
		set(&x.arg)
		set(&x.arg2)
		set(&x.sep)
		set(&x.filter)
		for i := range x.order {
			set(&x.order[i].expr)
		}
	case *windowExpr:
		for i := range x.args {
			set(&x.args[i])
		}
		set(&x.filter)
		for i := range x.spec.partition {
			set(&x.spec.partition[i])
		}
		for i := range x.spec.order {
			set(&x.spec.order[i].expr)
		}
	}
}
