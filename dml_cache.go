package sqlite

import (
	"fmt"
	"strings"
)

// Cached DML plans. UPDATE and DELETE are parsed once per statement text and
// the plan is cloned per execution, so a prepared statement does not re-parse
// its SQL and parameters are bound instead of substituted.

const dmlPlanCacheLimit = 64

func cloneSetAssign(s setAssign) setAssign {
	s.expr = cloneExpr(s.expr)
	return s
}

func cloneUpdatePlan(p *updatePlan) *updatePlan {
	c := *p
	c.sets = make([]setAssign, len(p.sets))
	for i, s := range p.sets {
		c.sets[i] = cloneSetAssign(s)
	}
	c.where = cloneExpr(p.where)
	c.noteParams()
	// The compiled rowid bounds hold pointers into the tree they were compiled from, and
	// this clone has its own: keeping them would bind the clone's parameters into a plan
	// that still reads the cached plan's placeholders. It is recompiled on first use.
	c.bounds = nil
	c.terms = nil
	return &c
}

// noteParams collects the placeholders of the plan's own trees, so binding an
// execution is a loop over them instead of a walk of every expression.
func (p *updatePlan) noteParams() {
	// A fresh slice: a cloned plan copies the struct, so reusing the copied backing
	// array would overwrite the cached plan's pointer list with this clone's nodes.
	p.params = nil
	p.maxParam = 0
	add := func(e qexpr) {
		walkExpr(e, func(n qexpr) {
			if q, ok := n.(*qparam); ok {
				p.params = append(p.params, q)
				if q.idx > p.maxParam {
					p.maxParam = q.idx
				}
			}
		})
	}
	for _, s := range p.sets {
		add(s.expr)
	}
	add(p.where)
}

func (p *deletePlan) noteParams() {
	p.params = nil
	p.maxParam = 0
	walkExpr(p.where, func(n qexpr) {
		if q, ok := n.(*qparam); ok {
			p.params = append(p.params, q)
			if q.idx > p.maxParam {
				p.maxParam = q.idx
			}
		}
	})
}

func cloneDeletePlan(p *deletePlan) *deletePlan {
	c := *p
	c.where = cloneExpr(p.where)
	c.noteParams()
	// The compiled rowid bounds hold pointers into the tree they were compiled from, and
	// this clone has its own: keeping them would bind the clone's parameters into a plan
	// that still reads the cached plan's placeholders. It is recompiled on first use.
	c.bounds = nil
	c.terms = nil
	return &c
}

func (db *DB) cachedUpdatePlan(sql string) (*updatePlan, error) {
	db.dmlMu.Lock()
	if p, ok := db.updatePlans[sql]; ok {
		cp := cloneUpdatePlan(p)
		db.dmlMu.Unlock()
		return cp, nil
	}
	db.dmlMu.Unlock()
	p, err := parseUpdate(sql)
	if err != nil {
		return nil, err
	}
	p.sql = sql
	p.noteParams()
	if db.dmlMu.Lock(); true {
		if db.updatePlans == nil || len(db.updatePlans) >= dmlPlanCacheLimit {
			db.updatePlans = make(map[string]*updatePlan)
		}
		db.updatePlans[sql] = cloneUpdatePlan(p)
		db.dmlMu.Unlock()
	}
	return p, nil
}

func (db *DB) cachedDeletePlan(sql string) (*deletePlan, error) {
	db.dmlMu.Lock()
	if p, ok := db.deletePlans[sql]; ok {
		cp := cloneDeletePlan(p)
		db.dmlMu.Unlock()
		return cp, nil
	}
	db.dmlMu.Unlock()
	p, err := parseDelete(sql)
	if err != nil {
		return nil, err
	}
	p.sql = sql
	p.noteParams()
	db.dmlMu.Lock()
	if db.deletePlans == nil || len(db.deletePlans) >= dmlPlanCacheLimit {
		db.deletePlans = make(map[string]*deletePlan)
	}
	db.deletePlans[sql] = cloneDeletePlan(p)
	db.dmlMu.Unlock()
	return p, nil
}

// storeUpdatePlan replaces the cached plan with a resolved copy, so the next
// execution of the same statement text skips resolution.
func (db *DB) storeUpdatePlan(p *updatePlan) {
	if p.sql == "" {
		return
	}
	db.dmlMu.Lock()
	if _, ok := db.updatePlans[p.sql]; ok {
		db.updatePlans[p.sql] = cloneUpdatePlan(p)
	}
	db.dmlMu.Unlock()
}

// storeDeletePlan replaces the cached plan with a resolved copy.
func (db *DB) storeDeletePlan(p *deletePlan) {
	if p.sql == "" {
		return
	}
	db.dmlMu.Lock()
	if _, ok := db.deletePlans[p.sql]; ok {
		db.deletePlans[p.sql] = cloneDeletePlan(p)
	}
	db.dmlMu.Unlock()
}

// bindingBuffer returns the plan's reusable argument bindings.
func (p *updatePlan) bindingBuffer() *paramBindings { return &p.bind }

func (p *deletePlan) bindingBuffer() *paramBindings { return &p.bind }

// refill converts the arguments into the existing binding slice, which a
// prepared statement reuses on every execution.
// refillTx is refill for a transaction: a string argument is copied into the
// transaction's text arena instead of a fresh allocation per statement. The arena is
// reset first, because the previous statement's values are no longer read.
func (b *paramBindings) refillTx(t *Tx, args []any) (*paramBindings, error) {
	if cap(b.vals) < len(args) {
		b.vals = make([]Value, len(args))
	} else {
		b.vals = b.vals[:len(args)]
	}
	if t != nil {
		t.argText = t.argText[:0]
	}
	for i, a := range args {
		var v Value
		var err error
		if t != nil {
			v, err = t.argValue(a)
		} else {
			v, err = argValue(a)
		}
		if err != nil {
			return nil, err
		}
		b.vals[i] = v
	}
	return b, nil
}

func (b *paramBindings) refill(args []any) (*paramBindings, error) {
	if cap(b.vals) < len(args) {
		b.vals = make([]Value, len(args))
	} else {
		b.vals = b.vals[:len(args)]
	}
	for i, a := range args {
		v, err := argValue(a)
		if err != nil {
			return nil, err
		}
		b.vals[i] = v
	}
	return b, nil
}

// newParamBindings converts the arguments once per execution.
func newParamBindings(args []any) (*paramBindings, error) {
	b := &paramBindings{vals: make([]Value, len(args))}
	for i, a := range args {
		v, err := argValue(a)
		if err != nil {
			return nil, err
		}
		b.vals[i] = v
	}
	return b, nil
}

func checkParamCount(max, n int) error {
	if max > n || n > max {
		return fmt.Errorf("sqlite: %d arguments for %d placeholders", n, max)
	}
	return nil
}

func bindUpdatePlan(p *updatePlan, args []any) error {
	b, err := p.bindingBuffer().refill(args)
	if err != nil {
		return err
	}
	if p.params == nil {
		p.noteParams()
	}
	for _, q := range p.params {
		q.b = b
	}
	return checkParamCount(p.maxParam, len(args))
}

// bindUpdatePlanTx binds through the transaction's text arena.
func bindUpdatePlanTx(t *Tx, p *updatePlan, args []any) error {
	return bindUpdateParams(p, p.bindingBuffer(), t, args)
}

func bindUpdateParams(p *updatePlan, buf *paramBindings, t *Tx, args []any) error {
	b, err := buf.refillTx(t, args)
	if err != nil {
		return err
	}
	if p.params == nil {
		p.noteParams()
	}
	for _, q := range p.params {
		q.b = b
	}
	return checkParamCount(p.maxParam, len(args))
}

// bindDeletePlanTx binds through the transaction's text arena.
func bindDeletePlanTx(t *Tx, p *deletePlan, args []any) error {
	b, err := p.bindingBuffer().refillTx(t, args)
	if err != nil {
		return err
	}
	if p.params == nil {
		p.noteParams()
	}
	for _, q := range p.params {
		q.b = b
	}
	return checkParamCount(p.maxParam, len(args))
}

func bindDeletePlan(p *deletePlan, args []any) error {
	b, err := p.bindingBuffer().refill(args)
	if err != nil {
		return err
	}
	if p.params == nil {
		p.noteParams()
	}
	for _, q := range p.params {
		q.b = b
	}
	return checkParamCount(p.maxParam, len(args))
}

// paramDMLStatement reports whether sql is an UPDATE or DELETE with
// placeholders that the plan cache can run.
func paramDMLStatement(db *DB, sql string, args []any) bool {
	if len(args) == 0 {
		return false
	}
	return db.stmtParamKind(sql)&kindParamDML != 0
}

func (db *DB) execParamDML(sql string, args []any) (Result, bool, error) {
	i := skipSpace(sql, 0)
	if hasWordAt(sql, i, "UPDATE") {
		// A derived FROM needs the text path, which materialises it.
		if _, _, _, ok, err := splitUpdateFromSubquery(sql); err != nil {
			return Result{}, true, err
		} else if ok {
			return Result{}, false, nil
		}
	}
	switch {
	case hasWordAt(sql, i, "UPDATE"):
		p, err := db.cachedUpdatePlan(sql)
		if err != nil {
			return Result{}, true, err
		}
		if err := bindUpdatePlan(p, args); err != nil {
			return Result{}, true, err
		}
		res, err := db.runUpdatePlan(p)
		return res, true, err
	case hasWordAt(sql, i, "DELETE"):
		p, err := db.cachedDeletePlan(strings.TrimSpace(sql))
		if err != nil {
			return Result{}, true, err
		}
		if err := bindDeletePlan(p, args); err != nil {
			return Result{}, true, err
		}
		res, err := db.runDeletePlan(p)
		return res, true, err
	}
	return Result{}, false, nil
}

func (t *Tx) execParamDML(sql string, args []any) (Result, bool, error) {
	i := skipSpace(sql, 0)
	if hasWordAt(sql, i, "UPDATE") {
		if _, _, _, ok, err := splitUpdateFromSubquery(sql); err != nil {
			return Result{}, true, err
		} else if ok {
			return Result{}, false, nil
		}
	}
	switch {
	case hasWordAt(sql, i, "UPDATE"):
		p, err := t.db.cachedUpdatePlan(sql)
		if err != nil {
			return Result{}, true, err
		}
		if err := bindUpdatePlanTx(t, p, args); err != nil {
			return Result{}, true, err
		}
		res, err := t.runUpdatePlan(p)
		return res, true, err
	case hasWordAt(sql, i, "DELETE"):
		p, err := t.db.cachedDeletePlan(strings.TrimSpace(sql))
		if err != nil {
			return Result{}, true, err
		}
		if err := bindDeletePlanTx(t, p, args); err != nil {
			return Result{}, true, err
		}
		res, err := t.runDeletePlan(p)
		return res, true, err
	}
	return Result{}, false, nil
}

// execParamDMLStmt runs a statement's own cached UPDATE or DELETE plan inside
// the transaction the statement belongs to.
func (t *Tx) execParamDMLStmt(s *Stmt, args []any) (Result, bool, error) {
	upd, del, ok, err := s.planFor()
	if err != nil || !ok {
		return Result{}, ok, err
	}
	if upd != nil {
		if err := bindUpdatePlanTx(t, upd, args); err != nil {
			return Result{}, true, err
		}
		res, err := t.runUpdatePlan(upd)
		return res, true, err
	}
	if err := bindDeletePlanTx(t, del, args); err != nil {
		return Result{}, true, err
	}
	res, err := t.runDeletePlan(del)
	return res, true, err
}

// execParamDMLStmt runs a statement's own cached UPDATE or DELETE plan in its
// own transaction.
func (db *DB) execParamDMLStmt(s *Stmt, args []any) (Result, bool, error) {
	upd, del, ok, err := s.planFor()
	if err != nil || !ok {
		return Result{}, ok, err
	}
	if upd != nil {
		if err := bindUpdatePlan(upd, args); err != nil {
			return Result{}, true, err
		}
		res, err := db.runUpdatePlan(upd)
		return res, true, err
	}
	if err := bindDeletePlan(del, args); err != nil {
		return Result{}, true, err
	}
	res, err := db.runDeletePlan(del)
	return res, true, err
}

// execParamInsert runs a cached INSERT plan in its own transaction.
func (db *DB) execParamInsert(sql string, args []any) (Result, bool, error) {
	p, ok, err := db.cachedInsertPlan(sql)
	if err != nil || !ok {
		return Result{}, ok, err
	}
	tx, err := db.Begin()
	if err != nil {
		return Result{}, true, err
	}
	res, handled, err := tx.execParamInsert(sql, args)
	if err != nil || !handled {
		// A virtual table (or another shape the plan cannot write) is left to the
		// text path, which knows how to rewrite the statement.
		tx.Rollback()
		return Result{}, handled, err
	}
	_ = p
	if err := tx.Commit(); err != nil {
		return Result{}, true, err
	}
	return res, true, nil
}
