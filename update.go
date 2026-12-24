package sqlite

import (
	"fmt"
	"strings"
)

type setAssign struct {
	name string
	idx  int // -1 is the rowid pseudo-column, -2 unresolved
	expr qexpr
	def  bool // SET column = DEFAULT
}

type updatePlan struct {
	table     string
	sets      []setAssign
	where     qexpr
	corr      []corrSub
	mode      string
	fromName  string
	fromAlias string
	// sql names the statement the plan was parsed from. The resolved* fields
	// record the schema the set and where expressions were resolved against, so
	// a cached plan is not resolved again while that schema stands: the schema
	// cookie changes with DDL and the column count covers a temporary table.
	sql             string
	resolvedCookie  uint32
	resolvedCols    int
	resolvedFrom    string
	resolvedSrcCols int
	// tab caches the table this plan was resolved against, so a repeated
	// autocommit statement does not pay db.Table's read lock (an fcntl) and
	// schema clone again. tabCookie names the schema version it came from.
	tab       *Table
	tabCookie uint32
	// bounds is the compiled rowid bound plan of the WHERE clause.
	bounds *rowidBoundPlan
	// params holds the plan's placeholders and maxParam the highest index, collected
	// once when the plan is cloned, so binding an execution does not walk the trees.
	params   []*qparam
	maxParam int
	// terms is the WHERE split into AND terms, and bind the argument values,
	// both reused across executions of a prepared statement.
	terms []qexpr
	bind  paramBindings
}

type deletePlan struct {
	table          string
	where          qexpr
	corr           []corrSub
	sql            string
	resolvedCookie uint32
	resolvedCols   int
	tab            *Table
	tabCookie      uint32
	terms          []qexpr
	bounds         *rowidBoundPlan
	bind           paramBindings
	// params holds the plan's placeholders and maxParam the highest index, collected
	// once when the plan is cloned.
	params   []*qparam
	maxParam int
}

func (db *DB) execUpdate(sql string, corr []corrSub) (Result, error) {
	if sel, alias, rewritten, ok, err := splitUpdateFromSubquery(sql); err != nil {
		return Result{}, err
	} else if ok {
		tx, err := db.Begin()
		if err != nil {
			return Result{}, err
		}
		res, err := tx.execUpdateDerived(rewritten, sel, alias, corr)
		if err != nil {
			tx.Rollback()
			return Result{}, err
		}
		if err := tx.Commit(); err != nil {
			return Result{}, err
		}
		return res, nil
	}
	p, err := parseUpdate(sql)
	if err != nil {
		return Result{}, err
	}
	p.corr = corr
	return db.runUpdatePlan(p)
}

func (db *DB) runUpdatePlan(p *updatePlan) (Result, error) {
	if res, ok, err := db.ftsContentlessDMLSQL(p.sql); err != nil || ok {
		return res, err
	}
	tab := p.tabFor(db)
	view := false
	if tab == nil {
		var err error
		tab, err = db.Table(p.table)
		if err != nil {
			v := db.viewLookup(p.table)
			if v == nil {
				return Result{}, err
			}
			tab, err = db.viewTable(v)
			if err != nil {
				return Result{}, err
			}
			view = true
		} else {
			p.rememberTab(db, tab)
		}
	}
	var src *Table
	var err error
	if p.fromName != "" {
		src, err = db.Table(p.fromName)
		if err != nil {
			return Result{}, err
		}
		if p.resolvedFrom != p.fromName || p.resolvedCookie != db.hdr.SchemaCookie ||
			p.resolvedCols != len(tab.Columns) || p.resolvedSrcCols != len(src.Columns) {
			if err := p.resolveFrom(tab, src); err != nil {
				return Result{}, err
			}
			p.noteResolved(db, tab, p.fromName, len(src.Columns))
			db.storeUpdatePlan(p)
		}
	} else if p.resolvedFrom != "" || p.resolvedCookie != db.hdr.SchemaCookie || p.resolvedCols != len(tab.Columns) {
		if err := p.resolve(tab); err != nil {
			return Result{}, err
		}
		p.noteResolved(db, tab, "", 0)
		db.storeUpdatePlan(p)
	}
	tx, err := db.Begin()
	if err != nil {
		return Result{}, err
	}
	if err := tx.prepareReturning(tab); err != nil {
		tx.Rollback()
		return Result{}, err
	}
	var res Result
	if view {
		if src != nil {
			res, err = runUpdateViewFrom(tx, tab, src, p)
		} else {
			res, err = runUpdateView(tx, tab, p)
		}
	} else if src != nil {
		res, err = runUpdateFrom(tx, tab, src, p)
	} else {
		res, err = runUpdate(tx, tab, p)
	}
	if err != nil {
		if p.mode == "FAIL" {
			_ = tx.Commit()
			return res, err
		}
		tx.Rollback()
		return Result{}, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	return res, nil
}

func (t *Tx) execUpdate(sql string, corr []corrSub) (Result, error) {
	if sel, alias, rewritten, ok, err := splitUpdateFromSubquery(sql); err != nil {
		return Result{}, err
	} else if ok {
		return t.execUpdateDerived(rewritten, sel, alias, corr)
	}
	p, err := parseUpdate(sql)
	if err != nil {
		return Result{}, err
	}
	p.corr = corr
	return t.runUpdatePlan(p)
}

func (t *Tx) runUpdatePlan(p *updatePlan) (Result, error) {
	// A contentless table the C library created has no content table, so its DELETE and
	// UPDATE go through the postings rewrite with the rows named by rowid. The cached-plan
	// paths reach here directly, which is why the dispatch lives here as well as at the
	// statement entry points.
	if res, ok, err := t.ftsContentlessDMLSQL(p.sql); err != nil || ok {
		return res, err
	}
	tab, ok := t.tables[foldName(p.table)]
	view := false
	if !ok {
		if v := t.views[foldName(p.table)]; v != nil {
			var err error
			tab, err = t.db.viewTable(v)
			if err != nil {
				return Result{}, err
			}
			view = true
		} else {
			return Result{}, fmt.Errorf("%w: %s", ErrNoTable, p.table)
		}
	}
	var src *Table
	if p.fromName != "" {
		src = t.tables[foldName(p.fromName)]
		if src == nil {
			return Result{}, fmt.Errorf("%w: %s", ErrNoTable, p.fromName)
		}
		if p.resolvedFrom != p.fromName || p.resolvedCookie != t.db.hdr.SchemaCookie ||
			p.resolvedCols != len(tab.Columns) || p.resolvedSrcCols != len(src.Columns) {
			if err := p.resolveFrom(tab, src); err != nil {
				return Result{}, err
			}
			p.noteResolved(t.db, tab, p.fromName, len(src.Columns))
		}
	} else if p.resolvedFrom != "" || p.resolvedCookie != t.db.hdr.SchemaCookie || p.resolvedCols != len(tab.Columns) {
		if err := p.resolve(tab); err != nil {
			return Result{}, err
		}
		p.noteResolved(t.db, tab, "", 0)
	}
	if err := t.prepareReturning(tab); err != nil {
		return Result{}, err
	}
	var res Result
	var uerr error
	if view {
		if src != nil {
			res, uerr = runUpdateViewFrom(t, tab, src, p)
		} else {
			res, uerr = runUpdateView(t, tab, p)
		}
	} else if src != nil {
		res, uerr = runUpdateFrom(t, tab, src, p)
	} else {
		res, uerr = runUpdate(t, tab, p)
	}
	if uerr != nil {
		if p.mode == "ROLLBACK" {
			_ = t.Rollback()
		}
		return res, uerr
	}
	return res, nil
}

func (db *DB) execDelete(sql string, corr []corrSub) (Result, error) {
	p, err := parseDelete(sql)
	if err != nil {
		return Result{}, err
	}
	p.corr = corr
	return db.runDeletePlan(p)
}

func (db *DB) runDeletePlan(p *deletePlan) (Result, error) {
	if res, ok, err := db.ftsContentlessDMLSQL(p.sql); err != nil || ok {
		return res, err
	}
	tab := p.tabFor(db)
	view := false
	if tab == nil {
		var err error
		tab, err = db.Table(p.table)
		if err != nil {
			v := db.viewLookup(p.table)
			if v == nil {
				return Result{}, err
			}
			tab, err = db.viewTable(v)
			if err != nil {
				return Result{}, err
			}
			view = true
		} else {
			p.rememberTab(db, tab)
		}
	}
	if p.resolvedCookie != db.hdr.SchemaCookie || p.resolvedCols != len(tab.Columns) {
		if err := p.resolve(tab); err != nil {
			return Result{}, err
		}
		p.resolvedCookie, p.resolvedCols = db.hdr.SchemaCookie, len(tab.Columns)
		db.storeDeletePlan(p)
	}
	tx, err := db.Begin()
	if err != nil {
		return Result{}, err
	}
	if err := tx.prepareReturning(tab); err != nil {
		tx.Rollback()
		return Result{}, err
	}
	var res Result
	if view {
		res, err = runDeleteView(tx, tab, p)
	} else {
		res, err = runDelete(tx, tab, p)
	}
	if err != nil {
		tx.Rollback()
		return Result{}, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	return res, nil
}

func (t *Tx) execDelete(sql string, corr []corrSub) (Result, error) {
	p, err := parseDelete(sql)
	if err != nil {
		return Result{}, err
	}
	p.corr = corr
	return t.runDeletePlan(p)
}

func (t *Tx) runDeletePlan(p *deletePlan) (Result, error) {
	if res, ok, err := t.ftsContentlessDMLSQL(p.sql); err != nil || ok {
		return res, err
	}
	tab, ok := t.tables[foldName(p.table)]
	view := false
	if !ok {
		if v := t.views[foldName(p.table)]; v != nil {
			var err error
			tab, err = t.db.viewTable(v)
			if err != nil {
				return Result{}, err
			}
			view = true
		} else {
			return Result{}, fmt.Errorf("%w: %s", ErrNoTable, p.table)
		}
	}
	if p.resolvedCookie != t.db.hdr.SchemaCookie || p.resolvedCols != len(tab.Columns) {
		if err := p.resolve(tab); err != nil {
			return Result{}, err
		}
		p.resolvedCookie, p.resolvedCols = t.db.hdr.SchemaCookie, len(tab.Columns)
	}
	if err := t.prepareReturning(tab); err != nil {
		return Result{}, err
	}
	if view {
		return runDeleteView(t, tab, p)
	}
	return runDelete(t, tab, p)
}

func parseUpdate(sql string) (*updatePlan, error) {
	toks, err := lexSQL(sql)
	if err != nil {
		return nil, err
	}
	p := &tokParser{toks: toks}
	if !p.word("UPDATE") {
		return nil, fmt.Errorf("%w: expected UPDATE", ErrSyntax)
	}
	mode := ""
	if p.word("OR") {
		op := p.next()
		if op == nil || op.kind != tokIdent {
			return nil, fmt.Errorf("%w: UPDATE OR action", ErrSyntax)
		}
		switch strings.ToUpper(op.text) {
		case "IGNORE", "REPLACE", "ABORT", "FAIL", "ROLLBACK":
			mode = strings.ToUpper(op.text)
		default:
			return nil, fmt.Errorf("%w: UPDATE OR %s", ErrUnsupported, op.text)
		}
	}
	t := p.next()
	if t == nil || t.kind != tokIdent {
		return nil, fmt.Errorf("%w: table name", ErrSyntax)
	}
	plan := &updatePlan{table: t.text, mode: mode, sql: sql}
	if !p.word("SET") {
		return nil, fmt.Errorf("%w: expected SET", ErrSyntax)
	}
	for {
		// A parenthesised target list assigns a row value to several columns.
		var names []string
		if p.punct("(") {
			for {
				t := p.next()
				if t == nil || t.kind != tokIdent {
					return nil, fmt.Errorf("%w: assignment target", ErrSyntax)
				}
				names = append(names, t.text)
				if p.punct(")") {
					break
				}
				if !p.punct(",") {
					return nil, fmt.Errorf("%w: expected , or ) in the assignment target list", ErrSyntax)
				}
			}
		} else {
			t := p.next()
			if t == nil || t.kind != tokIdent {
				return nil, fmt.Errorf("%w: assignment target", ErrSyntax)
			}
			names = []string{t.text}
		}
		if !p.op("=") {
			return nil, fmt.Errorf("%w: expected =", ErrSyntax)
		}
		def := p.word("DEFAULT")
		var e qexpr
		if !def {
			e, err = p.arith()
			if err != nil {
				return nil, err
			}
		}
		if len(names) > 1 {
			rv, ok := e.(*qrow)
			if !ok || len(rv.items) != len(names) {
				return nil, fmt.Errorf("%w: row value size mismatch", ErrSyntax)
			}
			for i, name := range names {
				plan.sets = append(plan.sets, setAssign{name: name, idx: -2, expr: rv.items[i], def: def})
			}
		} else {
			plan.sets = append(plan.sets, setAssign{name: names[0], idx: -2, expr: e, def: def})
		}
		if !p.punct(",") {
			break
		}
	}
	if p.word("FROM") {
		t := p.next()
		if t == nil || t.kind != tokIdent {
			return nil, fmt.Errorf("%w: FROM table", ErrSyntax)
		}
		plan.fromName = t.text
		plan.fromAlias = t.text
		if p.word("AS") {
			a := p.next()
			if a == nil || a.kind != tokIdent {
				return nil, fmt.Errorf("%w: FROM alias", ErrSyntax)
			}
			plan.fromAlias = a.text
		}
	}
	if p.word("WHERE") {
		e, err := p.orExpr()
		if err != nil {
			return nil, err
		}
		plan.where = e
	}
	if p.punct(";") {
		p.next()
	}
	if p.pos != len(p.toks) {
		return nil, fmt.Errorf("%w: trailing tokens", ErrSyntax)
	}
	return plan, nil
}

func parseDelete(sql string) (*deletePlan, error) {
	toks, err := lexSQL(sql)
	if err != nil {
		return nil, err
	}
	p := &tokParser{toks: toks}
	if !p.word("DELETE") {
		return nil, fmt.Errorf("%w: expected DELETE", ErrSyntax)
	}
	if !p.word("FROM") {
		return nil, fmt.Errorf("%w: expected FROM", ErrSyntax)
	}
	t := p.next()
	if t == nil || t.kind != tokIdent {
		return nil, fmt.Errorf("%w: table name", ErrSyntax)
	}
	// The plan records the statement it came from: a caller that has to re-dispatch the
	// statement (a contentless full text table, for one) needs it, and the field was
	// documented as holding it while nothing ever set it.
	plan := &deletePlan{table: t.text, sql: sql}
	if p.word("WHERE") {
		e, err := p.orExpr()
		if err != nil {
			return nil, err
		}
		plan.where = e
	}
	if p.punct(";") {
		p.next()
	}
	if p.pos != len(p.toks) {
		return nil, fmt.Errorf("%w: trailing tokens", ErrSyntax)
	}
	return plan, nil
}

// noteResolved records the schema a plan was resolved against.
// tabFor returns the table cached from an earlier execution of this plan, or nil
// when the schema has changed and the table must be looked up again.
func (p *updatePlan) tabFor(db *DB) *Table {
	if p.tab != nil && p.tabCookie == db.hdr.SchemaCookie && foldName(p.tab.Name) == foldName(p.table) {
		return p.tab
	}
	return nil
}

func (p *updatePlan) rememberTab(db *DB, tab *Table) {
	p.tab, p.tabCookie = tab, db.hdr.SchemaCookie
}

// tabFor is tabFor for a DELETE plan.
func (p *deletePlan) tabFor(db *DB) *Table {
	if p.tab != nil && p.tabCookie == db.hdr.SchemaCookie && foldName(p.tab.Name) == foldName(p.table) {
		return p.tab
	}
	return nil
}

func (p *deletePlan) rememberTab(db *DB, tab *Table) {
	p.tab, p.tabCookie = tab, db.hdr.SchemaCookie
}

// rowidRange reports the rowid bounds the WHERE gives, using the terms cached
// with the plan.
func (p *updatePlan) rowidRange(tab *Table) (rowidRangeSpec, bool) {
	if p.where == nil {
		return rowidRangeSpec{}, false
	}
	if p.terms == nil {
		p.terms = andTerms(p.where)
	}
	return p.boundPlan(tab).eval()
}

// boundPlan compiles the clause once per table, and reuses it while that table stands: a
// plan that runs a thousand times should not walk its WHERE clause every time.
func (p *updatePlan) boundPlan(tab *Table) *rowidBoundPlan {
	if p.bounds != nil && p.bounds.tab == tab {
		return p.bounds
	}
	p.bounds = compileRowidBounds(tab, p.terms)
	if p.bounds == nil {
		p.bounds = &rowidBoundPlan{}
	}
	p.bounds.tab = tab
	return p.bounds
}

// rowidRange is rowidRange for a DELETE plan.
func (p *deletePlan) rowidRange(tab *Table) (rowidRangeSpec, bool) {
	if p.where == nil {
		return rowidRangeSpec{}, false
	}
	if p.terms == nil {
		p.terms = andTerms(p.where)
	}
	if p.bounds != nil && p.bounds.tab == tab {
		return p.bounds.eval()
	}
	p.bounds = compileRowidBounds(tab, p.terms)
	if p.bounds == nil {
		p.bounds = &rowidBoundPlan{}
	}
	p.bounds.tab = tab
	return p.bounds.eval()
}

func (p *updatePlan) noteResolved(db *DB, tab *Table, from string, srcCols int) {
	p.resolvedCookie = db.hdr.SchemaCookie
	p.resolvedCols = len(tab.Columns)
	p.resolvedFrom = from
	p.resolvedSrcCols = srcCols
}

func (p *updatePlan) resolve(tab *Table) error {
	ts := []joinTable{{tab: tab, offset: 0}}
	for _, c := range p.corr {
		ts[0].extra = append(ts[0].extra, c.placeholder)
	}
	for i := range p.sets {
		name := p.sets[i].name
		if isRowidName(name) {
			p.sets[i].idx = -1
		} else {
			idx := columnIndex(tab, name)
			if idx < 0 {
				return fmt.Errorf("%w: no such column: %s", ErrNoTable, name)
			}
			p.sets[i].idx = idx
		}
		if p.sets[i].expr != nil {
			if err := resolveExprJoin(p.sets[i].expr, ts); err != nil {
				return err
			}
		}
	}
	if p.where != nil {
		return resolveExprJoin(p.where, ts)
	}
	return nil
}

func (p *updatePlan) resolveFrom(tab, src *Table) error {
	ts := []joinTable{{tab: tab, offset: 0, alias: tab.Name}, {tab: src, offset: len(tab.Columns), alias: p.fromAlias}}
	for i := range p.sets {
		name := p.sets[i].name
		if isRowidName(name) {
			p.sets[i].idx = -1
		} else {
			idx := columnIndex(tab, name)
			if idx < 0 {
				return fmt.Errorf("%w: no such column: %s", ErrNoTable, name)
			}
			p.sets[i].idx = idx
		}
		if p.sets[i].expr != nil {
			if err := resolveExprJoin(p.sets[i].expr, ts); err != nil {
				return err
			}
		}
	}
	if p.where != nil {
		return resolveExprJoin(p.where, ts)
	}
	return nil
}

func (p *deletePlan) resolve(tab *Table) error {
	if p.where == nil {
		return nil
	}
	ts := []joinTable{{tab: tab, offset: 0}}
	for _, c := range p.corr {
		ts[0].extra = append(ts[0].extra, c.placeholder)
	}
	return resolveExprJoin(p.where, ts)
}

func isRowidName(name string) bool {
	return strings.EqualFold(name, "rowid") || strings.EqualFold(name, "oid") || strings.EqualFold(name, "_rowid_")
}

func runUpdateFrom(t *Tx, tab, src *Table, p *updatePlan) (Result, error) {
	if t.blocked[foldName(tab.Name)] {
		return Result{}, fmt.Errorf("%w: table %s has an index or trigger", ErrUnsupported, tab.Name)
	}
	type upd struct {
		rowid int64
		vals  []Value
	}
	var updates []upd
	if err := t.w.scanTable(tab, func(rowid int64, vals []Value) error {
		tv := append([]Value(nil), vals...)
		if tab.RowidAlias >= 0 && tab.RowidAlias < len(tv) {
			tv[tab.RowidAlias] = Int(rowid)
		}
		var chosen []Value
		err := t.w.scanTable(src, func(sid int64, sv []Value) error {
			if chosen != nil {
				return nil
			}
			svv := append([]Value(nil), sv...)
			if src.RowidAlias >= 0 && src.RowidAlias < len(svv) {
				svv[src.RowidAlias] = Int(sid)
			}
			flat := append(append([]Value(nil), tv...), svv...)
			if p.where != nil {
				ok, err := p.where.eval(rowid, flat)
				if err != nil {
					return err
				}
				if !truth(ok) {
					return nil
				}
			}
			nv := append([]Value(nil), tv...)
			for _, set := range p.sets {
				if set.idx < 0 || set.idx >= len(nv) {
					return fmt.Errorf("%w: rowid assignment in UPDATE FROM", ErrUnsupported)
				}
				var v Value
				var err error
				if set.def {
					v = defaultValue(tab, set.idx)
				} else {
					v, err = set.expr.eval(rowid, flat)
					if err != nil {
						return err
					}
				}
				nv[set.idx] = v
			}
			chosen = nv
			return nil
		})
		if err != nil {
			return err
		}
		if chosen != nil {
			updates = append(updates, upd{rowid, chosen})
		}
		return nil
	}); err != nil {
		return Result{}, err
	}
	for _, u := range updates {
		if err := t.updateRow(tab.Name, u.rowid, u.rowid, u.vals); err != nil {
			return Result{}, err
		}
	}
	return Result{RowsAffected: int64(len(updates))}, nil
}

func runUpdate(t *Tx, tab *Table, p *updatePlan) (Result, error) {
	if t.updDepth >= len(t.updBufs) {
		t.updBufs = append(t.updBufs, updateBuf{})
	}
	depth := t.updDepth
	t.updDepth++
	buf := &t.updBufs[depth]
	buf.rows = buf.rows[:0]
	buf.overflow = buf.overflow[:0]
	res, err := runUpdateBody(t, tab, p, depth)
	t.updDepth--
	return res, err
}

func runUpdateBody(t *Tx, tab *Table, p *updatePlan, depth int) (Result, error) {
	if err := checkWritable(tab); err != nil {
		return Result{}, err
	}
	if t.blocked[foldName(tab.Name)] {
		return Result{}, fmt.Errorf("%w: table %s has an index or trigger", ErrUnsupported, tab.Name)
	}
	if tab.WithoutRowid {
		return runUpdateWithoutRowid(t, tab, p)
	}
	// The join table and the matched rows live on the transaction, so a statement
	// allocates neither.
	if cap(t.updTS) < 1 {
		t.updTS = make([]joinTable, 1)
	}
	ts := t.updTS[:1]
	ts[0] = joinTable{tab: tab, offset: 0}
	for _, c := range p.corr {
		ts[0].extra = append(ts[0].extra, c.placeholder)
	}
	t.updTS = ts
	buf := &t.updBufs[depth]
	// A range that names one rowid can match at most one row, so its values are copied
	// into a scratch slice the transaction reuses instead of one slice per statement.
	single := false
	var r rowidRangeSpec
	hasRange := false
	if rr, ok := p.rowidRange(tab); ok {
		r, hasRange = rr, true
		if r.hasLo && r.hasHi && r.lo == r.hi && r.loInc && r.hiInc {
			single = true
		}
	}
	var err error
	if single {
		// A range that names one rowid matches at most one row. Read it directly into
		// the transaction's scratch buffers instead of building a scan callback.
		vals, ok, lerr := t.w.lookupRowidInto(tab, r.lo, &t.updSingle, &buf.payload)
		if lerr != nil {
			return Result{}, lerr
		}
		if ok {
			err = t.collectUpdateRow(depth, tab, p, ts, true, r.lo, vals)
		}
	} else {
		collect := func(rowid int64, vals []Value) error {
			return t.collectUpdateRow(depth, tab, p, ts, false, rowid, vals)
		}
		if hasRange {
			err = t.w.scanTableRange(tab, r, collect)
		} else {
			err = t.w.scanTable(tab, collect)
		}
	}
	if err != nil {
		return Result{}, err
	}
	rows := buf.rows
	overflow := buf.overflow
	var n int64
	// One value slice serves every matched row: each is written before the next
	// is built. It lives on the transaction, so a statement that runs many times does
	// not allocate and zero it every time.
	if cap(t.updVals) < len(tab.Columns) {
		t.updVals = make([]Value, len(tab.Columns))
	}
	vals := t.updVals[:len(tab.Columns)]
	for _, r := range rows {
		applied, err := t.applyUpdateRow(tab, p, vals, r)
		if err != nil {
			return Result{RowsAffected: n}, err
		}
		if applied {
			n++
		}
	}
	// The rows past the materialise limit are read back one at a time. The WHERE
	// clause is evaluated again, because a write or a trigger fired by an earlier row
	// may have changed a row that has not been written yet.
	for _, rowid := range overflow {
		cur, ok, err := t.w.getRow(tab, rowid)
		if err != nil {
			return Result{RowsAffected: n}, err
		}
		if !ok {
			continue
		}
		r := rowMatch{rowid: rowid, vals: cur}
		if tab.RowidAlias >= 0 && tab.RowidAlias < len(r.vals) {
			r.vals[tab.RowidAlias] = Int(rowid)
		}
		if len(p.corr) > 0 {
			extra, err := t.evalCorr(p.corr, ts, r.vals)
			if err != nil {
				return Result{RowsAffected: n}, err
			}
			r.vals = append(r.vals, extra...)
		}
		if p.where != nil {
			ok, err := p.where.eval(rowid, r.vals)
			if err != nil {
				return Result{RowsAffected: n}, err
			}
			if !truth(ok) {
				continue
			}
		}
		applied, err := t.applyUpdateRow(tab, p, vals, r)
		if err != nil {
			return Result{RowsAffected: n}, err
		}
		if applied {
			n++
		}
	}
	return Result{RowsAffected: n}, nil
}

// collectUpdateRow adds one scanned row to the statement's match buffer,
// applying the WHERE and correlated expressions while the scan's row buffer is
// still valid.
func (t *Tx) collectUpdateRow(depth int, tab *Table, p *updatePlan, ts []joinTable, single bool, rowid int64, vals []Value) error {
	b := &t.updBufs[depth]
	if len(b.rows) >= updateRowMaterialiseLimit {
		// Past the limit only the rowid is kept, and the row is read again when it
		// is written, so a very large UPDATE does not hold one value slice per
		// matched row.
		b.overflow = append(b.overflow, rowid)
		return nil
	}
	var keep []Value
	if single && len(b.rows) == 0 {
		keep = vals
	} else {
		keep = append([]Value(nil), vals...)
	}
	row := rowMatch{rowid: rowid, vals: keep}
	if tab.RowidAlias >= 0 && tab.RowidAlias < len(row.vals) {
		row.vals[tab.RowidAlias] = Int(rowid)
	}
	if len(p.corr) > 0 {
		extra, err := t.evalCorr(p.corr, ts, row.vals)
		if err != nil {
			return err
		}
		row.vals = append(row.vals, extra...)
	}
	if p.where != nil {
		ok, err := p.where.eval(rowid, row.vals)
		if err != nil {
			return err
		}
		if !truth(ok) {
			return nil
		}
	}
	b.rows = append(b.rows, row)
	return nil
}

// applyUpdateRow evaluates the SET list for one matched row and writes it. It
// reports false when an OR IGNORE conflict skipped the row.
func (t *Tx) applyUpdateRow(tab *Table, p *updatePlan, vals []Value, r rowMatch) (bool, error) {
	for i := range vals {
		vals[i] = Null()
	}
	copy(vals, r.vals)
	newRowid := r.rowid
	for _, set := range p.sets {
		var v Value
		var err error
		if set.def {
			v = defaultValue(tab, set.idx)
		} else {
			v, err = set.expr.eval(r.rowid, r.vals)
			if err != nil {
				return false, err
			}
		}
		switch {
		case set.idx == -1 || set.idx == tab.RowidAlias:
			if v.Kind != KindInt {
				return false, fmt.Errorf("%w: rowid must be an integer", ErrConstraint)
			}
			newRowid = v.Int
			if set.idx == tab.RowidAlias {
				vals[set.idx] = Null()
			}
		default:
			vals[set.idx] = v
		}
	}
	if p.mode != "" {
		err := t.preflightUpdate(tab, r.rowid, newRowid, vals)
		if err != nil {
			switch p.mode {
			case "IGNORE":
				return false, nil
			case "REPLACE":
				if err := t.replaceUpdateConflicts(tab, r.rowid, newRowid, vals); err != nil {
					return false, err
				}
			default:
				return false, err
			}
		}
	}
	if err := t.updateRowKnown(tab.Name, r.rowid, newRowid, vals, r.vals); err != nil {
		return false, err
	}
	return true, nil
}

func runDeleteWithoutRowid(t *Tx, tab *Table, p *deletePlan) (Result, error) {
	if err := checkWritable(tab); err != nil {
		return Result{}, err
	}
	ts := []joinTable{{tab: tab, offset: 0}}
	for _, c := range p.corr {
		ts[0].extra = append(ts[0].extra, c.placeholder)
	}
	var rows [][]Value
	if err := t.scanWithoutRowidWrite(tab, func(vals []Value) error {
		vals = append([]Value(nil), vals...)
		if len(p.corr) > 0 {
			extra, err := t.evalCorr(p.corr, ts, vals)
			if err != nil {
				return err
			}
			vals = append(vals, extra...)
		}
		if p.where != nil {
			ok, err := p.where.eval(0, vals)
			if err != nil {
				return err
			}
			if !truth(ok) {
				return nil
			}
		}
		rows = append(rows, append([]Value(nil), vals[:len(tab.Columns)]...))
		return nil
	}); err != nil {
		return Result{}, err
	}
	for _, vals := range rows {
		if err := t.deleteWithoutRowid(tab, vals); err != nil {
			return Result{}, err
		}
	}
	return Result{RowsAffected: int64(len(rows))}, nil
}

func runUpdateWithoutRowid(t *Tx, tab *Table, p *updatePlan) (Result, error) {
	if err := checkWritable(tab); err != nil {
		return Result{}, err
	}
	ts := []joinTable{{tab: tab, offset: 0}}
	for _, c := range p.corr {
		ts[0].extra = append(ts[0].extra, c.placeholder)
	}
	var rows [][2][]Value
	if err := t.scanWithoutRowidWrite(tab, func(vals []Value) error {
		oldVals := append([]Value(nil), vals...)
		if len(p.corr) > 0 {
			extra, err := t.evalCorr(p.corr, ts, vals)
			if err != nil {
				return err
			}
			vals = append(vals, extra...)
		}
		if p.where != nil {
			ok, err := p.where.eval(0, vals)
			if err != nil {
				return err
			}
			if !truth(ok) {
				return nil
			}
		}
		newVals := make([]Value, len(tab.Columns))
		copy(newVals, oldVals)
		for _, set := range p.sets {
			if set.idx < 0 || set.idx >= len(newVals) {
				return fmt.Errorf("%w: rowid update on a WITHOUT ROWID table", ErrUnsupported)
			}
			var v Value
			if set.def {
				v = defaultValue(tab, set.idx)
			} else {
				var err error
				v, err = set.expr.eval(0, oldVals)
				if err != nil {
					return err
				}
			}
			newVals[set.idx] = v
		}
		rows = append(rows, [2][]Value{oldVals, newVals})
		return nil
	}); err != nil {
		return Result{}, err
	}
	n := int64(0)
	for _, pair := range rows {
		if p.mode != "" {
			err := t.preflightUpdateWithoutRowid(tab, pair[0], pair[1])
			if err != nil {
				switch p.mode {
				case "IGNORE":
					continue
				case "REPLACE":
					if err := t.replaceUpdateWithoutRowid(tab, pair[0], pair[1]); err != nil {
						return Result{}, err
					}
				default:
					return Result{}, err
				}
			}
		}
		if err := t.updateWithoutRowid(tab, pair[0], pair[1]); err != nil {
			return Result{}, err
		}
		n++
	}
	return Result{RowsAffected: n}, nil
}

func runDelete(t *Tx, tab *Table, p *deletePlan) (Result, error) {
	if err := checkWritable(tab); err != nil {
		return Result{}, err
	}
	if t.blocked[foldName(tab.Name)] {
		return Result{}, fmt.Errorf("%w: table %s has an index or trigger", ErrUnsupported, tab.Name)
	}
	if tab.WithoutRowid {
		return runDeleteWithoutRowid(t, tab, p)
	}
	ts := []joinTable{{tab: tab, offset: 0}}
	for _, c := range p.corr {
		ts[0].extra = append(ts[0].extra, c.placeholder)
	}
	var ids []int64
	scan := t.w.scanTable
	if r, ok := p.rowidRange(tab); ok {
		scan = func(tab *Table, fn func(int64, []Value) error) error {
			return t.w.scanTableRange(tab, r, fn)
		}
	}
	if err := scan(tab, func(rowid int64, vals []Value) error {
		vals = append([]Value(nil), vals...)
		if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) {
			vals[tab.RowidAlias] = Int(rowid)
		}
		if len(p.corr) > 0 {
			extra, err := t.evalCorr(p.corr, ts, vals)
			if err != nil {
				return err
			}
			vals = append(vals, extra...)
		}
		if p.where != nil {
			ok, err := p.where.eval(rowid, vals)
			if err != nil {
				return err
			}
			if !truth(ok) {
				return nil
			}
		}
		ids = append(ids, rowid)
		return nil
	}); err != nil {
		return Result{}, err
	}
	for _, id := range ids {
		if err := t.Delete(tab.Name, id); err != nil {
			return Result{}, err
		}
	}
	return Result{RowsAffected: int64(len(ids))}, nil
}

func (t *Tx) preflightUpdate(tab *Table, oldRowid, newRowid int64, vals []Value) error {
	if newRowid != oldRowid {
		if _, exists, err := t.w.getRow(tab, newRowid); err != nil {
			return err
		} else if exists {
			return fmt.Errorf("%w: rowid %d", ErrConstraint, newRowid)
		}
	}
	for _, idx := range t.indexesByTable[foldName(tab.Name)] {
		if !idx.Unique || len(idx.cols) == 0 {
			continue
		}
		ok, err := idx.matches(tab, newRowid, vals)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		key := idx.keyValues(tab, newRowid, vals)
		skip := false
		for _, v := range key[:len(idx.cols)] {
			if v.Kind == KindNull {
				skip = true
			}
		}
		if skip {
			continue
		}
		ids, err := t.w.indexConflictRowids(idx, key[:len(idx.cols)])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if id != oldRowid {
				return fmt.Errorf("%w: UNIQUE constraint failed: %s", ErrConstraint, idx.Name)
			}
		}
	}
	return nil
}

func (t *Tx) replaceUpdateConflicts(tab *Table, oldRowid, newRowid int64, vals []Value) error {
	if newRowid != oldRowid {
		if _, exists, err := t.w.getRow(tab, newRowid); err != nil {
			return err
		} else if exists {
			if err := t.delete(tab.Name, newRowid); err != nil {
				return err
			}
		}
	}
	for _, idx := range t.indexesByTable[foldName(tab.Name)] {
		if !idx.Unique || len(idx.cols) == 0 {
			continue
		}
		ok, err := idx.matches(tab, newRowid, vals)
		if err != nil || !ok {
			continue
		}
		key := idx.keyValues(tab, newRowid, vals)
		skip := false
		for _, v := range key[:len(idx.cols)] {
			if v.Kind == KindNull {
				skip = true
			}
		}
		if skip {
			continue
		}
		ids, err := t.w.indexConflictRowids(idx, key[:len(idx.cols)])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if id != oldRowid {
				if err := t.delete(tab.Name, id); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (t *Tx) preflightUpdateWithoutRowid(tab *Table, oldVals, newVals []Value) error {
	oldKey := withoutRowidKey(tab, oldVals)
	newKey := withoutRowidKey(tab, newVals)
	if equalValues(oldKey, newKey) {
		return nil
	}
	idx := pkIndexForTable(tab)
	exists, err := t.w.indexPrefixExists(idx, tab.RootPage, newKey)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("%w: UNIQUE constraint failed: %s", ErrConstraint, tab.Name)
	}
	return nil
}

func (t *Tx) replaceUpdateWithoutRowid(tab *Table, oldVals, newVals []Value) error {
	newKey := withoutRowidKey(tab, newVals)
	var victim []Value
	_ = t.w.scanWithoutRowidWrite(tab, func(vals []Value) error {
		if equalValues(vals, oldVals) {
			return nil
		}
		if equalValues(withoutRowidKey(tab, vals), newKey) {
			victim = append([]Value(nil), vals...)
		}
		return nil
	})
	if victim != nil {
		return t.deleteWithoutRowidRaw(tab, victim)
	}
	return nil
}

// splitUpdateFromSubquery recognises UPDATE ... FROM (SELECT ...) [AS] alias
// and returns the subquery text, the alias, and the statement rewritten to
// read the materialised table under that alias.
func splitUpdateFromSubquery(sql string) (sel, alias, rewritten string, ok bool, err error) {
	// Almost every UPDATE has no FROM at all, so the scan is skipped unless the
	// word appears. A false positive (a string literal holding "from") only
	// costs the scan this guard avoids.
	if !containsWordFold(sql, "FROM") {
		return "", "", "", false, nil
	}
	fromStart := -1
	depth := 0
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if c == '\'' || c == '"' || c == '`' {
			q := c
			i++
			for i < len(sql) {
				if sql[i] == q {
					if i+1 < len(sql) && sql[i+1] == q {
						i += 2
						continue
					}
					break
				}
				i++
			}
			continue
		}
		if c == '[' {
			for i < len(sql) && sql[i] != ']' {
				i++
			}
			continue
		}
		if c == '-' && i+1 < len(sql) && sql[i+1] == '-' {
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(sql) && sql[i+1] == '*' {
			i += 2
			for i+1 < len(sql) && !(sql[i] == '*' && sql[i+1] == '/') {
				i++
			}
			i++
			continue
		}
		if c == '(' {
			depth++
			continue
		}
		if c == ')' {
			depth--
			continue
		}
		if depth == 0 && (c == 'F' || c == 'f') && hasWordAt(sql, i, "FROM") {
			fromStart = i
			break
		}
	}
	if fromStart < 0 {
		return "", "", "", false, nil
	}
	i := skipSpace(sql, fromStart+len("FROM"))
	if i >= len(sql) || sql[i] != '(' {
		return "", "", "", false, nil
	}
	close, ok := matchingParen(sql, i)
	if !ok {
		return "", "", "", false, fmt.Errorf("%w: unbalanced parenthesised FROM", ErrSyntax)
	}
	sel = sql[i+1 : close]
	i = skipSpace(sql, close+1)
	if hasWordAt(sql, i, "AS") {
		i = skipSpace(sql, i+2)
	}
	// The alias is optional: SQLite accepts a derived table without one, so an
	// internal name is used when none is given.
	name, next, nerr := scanName(sql, i)
	if nerr != nil || name == "" || isSQLKeywordName(name) {
		name = "__derived_from"
		next = i
	}
	alias = name
	rewritten = strings.TrimRight(sql[:fromStart], " \t\n\r") + " FROM " + quoteIdent(alias) + sql[next:]
	return sel, alias, rewritten, true, nil
}

// execUpdateDerived runs an UPDATE whose FROM is a subquery. The subquery runs
// once into a table named after its alias, which the unchanged statement then
// reads, so the source is a snapshot and the alias resolves as usual.
// isSQLKeywordName reports whether a word cannot be a table alias.
func isSQLKeywordName(name string) bool {
	switch strings.ToUpper(name) {
	case "WHERE", "SET", "FROM", "RETURNING", "ORDER", "LIMIT", "GROUP", "HAVING", "ON", "JOIN", "WINDOW":
		return true
	}
	return false
}

func (t *Tx) execUpdateDerived(rewritten, sel, alias string, corr []corrSub) (Result, error) {
	// The subquery is materialised under a name of its own and the statement's uses of the
	// alias are renamed to it, so an alias that happens to name an existing table or view is
	// no longer a conflict. The C library shadows the outer name; renaming is how this
	// engine gives the subquery the same meaning.
	table := alias
	if t.tables[foldName(alias)] != nil || t.views[foldName(alias)] != nil {
		table = t.derivedFromName(alias)
		rewritten = renameFTSTableQualifier(rewritten, alias, table)
	}
	rows, err := t.Query(sel)
	if err != nil {
		return Result{}, err
	}
	names := append([]string(nil), rows.Columns()...)
	var data [][]Value
	for rows.Next() {
		data = append(data, append([]Value(nil), rows.Values()...))
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return Result{}, err
	}
	rows.Close()
	if len(names) == 0 {
		return Result{}, fmt.Errorf("%w: FROM subquery has no columns", ErrSyntax)
	}
	seen := make(map[string]bool, len(names))
	cols := make([]string, len(names))
	for i, n := range names {
		if n == "" || seen[foldName(n)] {
			n = fmt.Sprintf("col%d", i+1)
		}
		seen[foldName(n)] = true
		cols[i] = quoteIdent(n)
	}
	if _, err := t.CreateTable("CREATE TABLE " + quoteIdent(table) + "(" + strings.Join(cols, ", ") + ")"); err != nil {
		return Result{}, err
	}
	for _, vals := range data {
		if _, err := t.Insert(table, vals...); err != nil {
			return Result{}, err
		}
	}
	res, err := t.execUpdate(rewritten, corr)
	if derr := t.DropTable("DROP TABLE " + quoteIdent(table)); err == nil && derr != nil {
		err = derr
	}
	return res, err
}

// derivedFromName returns a table name that no table, view or shadow object uses, for
// materialising an UPDATE ... FROM (subquery).
func (t *Tx) derivedFromName(alias string) string {
	for i := 1; ; i++ {
		name := fmt.Sprintf("__derived_from_%d", i)
		if t.tables[foldName(name)] == nil && t.views[foldName(name)] == nil {
			return name
		}
	}
}

// renameFTSTableQualifier rewrites a table alias in a statement: the quoted FROM target and
// every qualified reference to it (alias.col). Quoted strings, quoted identifiers and
// comments are copied through untouched.
func renameFTSTableQualifier(sql, from, to string) string {
	quotedFrom := quoteIdent(from)
	quotedTo := quoteIdent(to)
	var b strings.Builder
	b.Grow(len(sql))
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			// A quoted string or identifier: copy it, replacing a quoted identifier that is
			// exactly the FROM target.
			q := c
			j := i + 1
			for j < len(sql) {
				if sql[j] == q {
					if j+1 < len(sql) && sql[j+1] == q {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			span := sql[i:j]
			if c == '"' && strings.EqualFold(span, quotedFrom) {
				b.WriteString(quotedTo)
			} else {
				b.WriteString(span)
			}
			i = j
			continue
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			j := i
			for j < len(sql) && sql[j] != '\n' {
				j++
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			j := i + 2
			for j+1 < len(sql) && !(sql[j] == '*' && sql[j+1] == '/') {
				j++
			}
			if j+1 < len(sql) {
				j += 2
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		case isSQLIdentStart(c):
			j := i
			for j < len(sql) && isSQLIdentChar(sql[j]) {
				j++
			}
			word := sql[i:j]
			k := skipSpace(sql, j)
			if strings.EqualFold(word, from) && k < len(sql) && sql[k] == '.' {
				// A qualified reference: alias.col becomes the materialised table.
				b.WriteString(quotedTo)
				i = j
				continue
			}
			b.WriteString(word)
			i = j
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func isSQLIdentStart(c byte) bool {
	return c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80
}

func isSQLIdentChar(c byte) bool {
	return isSQLIdentStart(c) || c >= '0' && c <= '9' || c == '$'
}

// containsWordFold reports whether word appears in s as a whole word, ignoring
// case. It scans bytes, so it allocates nothing.
func containsWordFold(s, word string) bool {
	n := len(word)
	for i := 0; i+n <= len(s); i++ {
		ok := true
		for k := 0; k < n; k++ {
			c := s[i+k]
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			if c != word[k] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if i > 0 && sqlIdentByte(s[i-1]) {
			continue
		}
		if i+n < len(s) && sqlIdentByte(s[i+n]) {
			continue
		}
		return true
	}
	return false
}

// sqlIdentByte reports whether a byte can continue an identifier.
func sqlIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}
