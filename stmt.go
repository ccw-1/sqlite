package sqlite

import (
	"strings"
	"sync"
)

const selectCacheLimit = 128

// Stmt is a prepared statement. It stores the SQL text and a database or
// transaction handle. Repeated execution uses the parsed-select cache when the
// statement is a SELECT without bound arguments.
type Stmt struct {
	db     *DB
	tx     *Tx
	query  string
	closed bool

	// mu guards the cached UPDATE or DELETE plan. A statement may be used by
	// several goroutines, and binding writes the argument values into the plan,
	// so one execution at a time.
	mu  sync.Mutex
	upd *updatePlan
	del *deletePlan
}

// Prepare creates a statement on the database. The SQL is validated when it is
// first executed, not at Prepare time.
func (db *DB) Prepare(query string) (*Stmt, error) {
	if err := validateSQL(query); err != nil {
		return nil, err
	}
	return &Stmt{db: db, query: query}, nil
}

// Prepare creates a statement on a transaction.
func (t *Tx) Prepare(query string) (*Stmt, error) {
	if err := validateSQL(query); err != nil {
		return nil, err
	}
	return &Stmt{db: t.db, tx: t, query: query}, nil
}

func (s *Stmt) Query(args ...any) (*Rows, error) {
	if s.closed {
		return nil, ErrDone
	}
	if s.tx != nil {
		return s.tx.Query(s.query, args...)
	}
	return s.db.Query(s.query, args...)
}

func (s *Stmt) Exec(args ...any) (Result, error) {
	if s.closed {
		return Result{}, ErrDone
	}
	if len(args) == 0 {
		if s.tx != nil {
			return s.tx.ExecArgs(s.query)
		}
		return s.db.ExecArgs(s.query)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tx != nil {
		if res, ok, err := s.tx.execParamDMLStmt(s, args); ok || err != nil {
			return res, err
		}
		return s.tx.ExecArgs(s.query, args...)
	}
	if s.db.sqlTx != nil {
		if res, ok, err := s.db.sqlTx.execParamDMLStmt(s, args); ok || err != nil {
			return res, err
		}
		return s.db.sqlTx.ExecArgs(s.query, args...)
	}
	if res, ok, err := s.db.execParamDMLStmt(s, args); ok || err != nil {
		return res, err
	}
	return s.db.ExecArgs(s.query, args...)
}

// planFor returns the statement's own UPDATE or DELETE plan, parsed once, so a
// prepared statement neither re-parses its SQL nor re-resolves its columns on
// every execution. The plan records the schema it was resolved against, so a
// schema change resolves it again. ok is false for anything else, which keeps
// the text path.
func (s *Stmt) planFor() (upd *updatePlan, del *deletePlan, ok bool, err error) {
	if s.upd != nil {
		return s.upd, nil, true, nil
	}
	if s.del != nil {
		return nil, s.del, true, nil
	}
	sql := s.query
	i := skipSpace(sql, 0)
	switch {
	case hasWordAt(sql, i, "UPDATE"):
		if _, _, _, derived, err := splitUpdateFromSubquery(sql); err != nil {
			return nil, nil, true, err
		} else if derived {
			return nil, nil, false, nil
		}
		p, err := s.db.cachedUpdatePlan(sql)
		if err != nil {
			return nil, nil, true, err
		}
		// The plan belongs to this statement; the global cache keeps its own.
		p.sql = ""
		s.upd = p
		return p, nil, true, nil
	case hasWordAt(sql, i, "DELETE"):
		p, err := s.db.cachedDeletePlan(strings.TrimSpace(sql))
		if err != nil {
			return nil, nil, true, err
		}
		p.sql = ""
		s.del = p
		return nil, p, true, nil
	}
	return nil, nil, false, nil
}

func (s *Stmt) Close() error {
	s.closed = true
	return nil
}

// cachedSelect returns a private copy of a parsed SELECT. The cache is keyed by
// the bound SQL text and capped at selectCacheLimit entries.
func (db *DB) cachedSelect(sql string) (*selectQuery, error) {
	db.stmtMu.Lock()
	if q, ok := db.stmtCache[sql]; ok {
		cp := cloneSelect(q)
		db.stmtMu.Unlock()
		return cp, nil
	}
	db.stmtMu.Unlock()
	q, err := parseSelect(sql)
	if err != nil {
		return nil, err
	}
	cp := cloneSelect(q)
	db.stmtMu.Lock()
	if db.stmtCache == nil {
		db.stmtCache = make(map[string]*selectQuery)
	}
	if len(db.stmtCache) >= selectCacheLimit {
		db.stmtCache = make(map[string]*selectQuery)
	}
	db.stmtCache[sql] = cp
	db.stmtMu.Unlock()
	return q, nil
}

func cloneSelect(q *selectQuery) *selectQuery {
	if q == nil {
		return nil
	}
	cp := *q
	cp.items = make([]selectItem, len(q.items))
	for i, it := range q.items {
		cp.items[i] = selectItem{name: it.name, label: it.label, expr: cloneExpr(it.expr)}
	}
	cp.from = make([]fromItem, len(q.from))
	for i, f := range q.from {
		cp.from[i] = f
		cp.from[i].on = cloneExpr(f.on)
		if len(f.using) > 0 {
			cp.from[i].using = append([]string(nil), f.using...)
		}
	}
	cp.where = cloneExpr(q.where)
	cp.group = make([]qexpr, len(q.group))
	for i, e := range q.group {
		cp.group[i] = cloneExpr(e)
	}
	cp.having = cloneExpr(q.having)
	cp.order = make([]orderTerm, len(q.order))
	for i, o := range q.order {
		cp.order[i] = orderTerm{expr: cloneExpr(o.expr), desc: o.desc, nullsSet: o.nullsSet, nullsFirst: o.nullsFirst}
	}
	if len(q.corr) > 0 {
		cp.corr = append([]corrSub(nil), q.corr...)
	}
	return &cp
}

func cloneExpr(e qexpr) qexpr {
	switch x := e.(type) {
	case nil:
		return nil
	case *qcol:
		y := *x
		return &y
	case *qlit:
		y := *x
		if x.v.Bytes != nil {
			y.v.Bytes = append([]byte(nil), x.v.Bytes...)
		}
		return &y
	case *aggExpr:
		a := &aggExpr{name: x.name, arg: cloneExpr(x.arg), arg2: cloneExpr(x.arg2), sep: cloneExpr(x.sep), filter: cloneExpr(x.filter), star: x.star, distinct: x.distinct}
		for _, o := range x.order {
			a.order = append(a.order, orderTerm{expr: cloneExpr(o.expr), desc: o.desc, nullsSet: o.nullsSet, nullsFirst: o.nullsFirst})
		}
		return a
	case *qneg:
		return &qneg{e: cloneExpr(x.e)}
	case *qnot:
		return &qnot{e: cloneExpr(x.e)}
	case *qisnull:
		return &qisnull{not: x.not, e: cloneExpr(x.e)}
	case *qbin:
		return &qbin{op: x.op, left: cloneExpr(x.left), right: cloneExpr(x.right)}
	case *qarith:
		return &qarith{op: x.op, left: cloneExpr(x.left), right: cloneExpr(x.right)}
	case *qconcat:
		return &qconcat{left: cloneExpr(x.left), right: cloneExpr(x.right)}
	case *qbit:
		return &qbit{op: x.op, left: cloneExpr(x.left), right: cloneExpr(x.right)}
	case *qbitnot:
		return &qbitnot{e: cloneExpr(x.e)}
	case *qisbool:
		return &qisbool{e: cloneExpr(x.e), want: x.want}
	case *qparam:
		return &qparam{idx: x.idx, text: x.text, given: x.given}
	case *qrow:
		items := make([]qexpr, len(x.items))
		for i, it := range x.items {
			items[i] = cloneExpr(it)
		}
		return &qrow{items: items}
	case *qmatches:
		return &qmatches{left: cloneExpr(x.left), pattern: cloneExpr(x.pattern)}
	case *inExpr:
		list := make([]qexpr, len(x.list))
		for i, it := range x.list {
			list[i] = cloneExpr(it)
		}
		return &inExpr{left: cloneExpr(x.left), list: list, not: x.not}
	case *windowExpr:
		w := &windowExpr{name: x.name, star: x.star, filter: cloneExpr(x.filter), specName: x.specName}
		for _, a := range x.args {
			w.args = append(w.args, cloneExpr(a))
		}
		for _, p := range x.spec.partition {
			w.spec.partition = append(w.spec.partition, cloneExpr(p))
		}
		for _, o := range x.spec.order {
			w.spec.order = append(w.spec.order, orderTerm{expr: cloneExpr(o.expr), desc: o.desc, nullsSet: o.nullsSet, nullsFirst: o.nullsFirst})
		}
		return w
	case *qlike:
		return &qlike{left: cloneExpr(x.left), pattern: cloneExpr(x.pattern), escape: cloneExpr(x.escape), glob: x.glob, not: x.not}
	case *qbetween:
		return &qbetween{left: cloneExpr(x.left), lo: cloneExpr(x.lo), hi: cloneExpr(x.hi), not: x.not}
	case *qcast:
		return &qcast{e: cloneExpr(x.e), typ: x.typ}
	case *qcollate:
		return &qcollate{e: cloneExpr(x.e), coll: x.coll}
	case *qcase:
		c := &qcase{base: cloneExpr(x.base), els: cloneExpr(x.els)}
		for _, w := range x.whens {
			c.whens = append(c.whens, whenClause{when: cloneExpr(w.when), then: cloneExpr(w.then)})
		}
		return c
	case *funcExpr:
		args := make([]qexpr, len(x.args))
		for i, a := range x.args {
			args[i] = cloneExpr(a)
		}
		return &funcExpr{name: x.name, args: args, db: x.db}
	}
	return e
}
