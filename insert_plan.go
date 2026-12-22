package sqlite

import (
	"errors"
	"fmt"
	"strings"
)

// Cached INSERT ... VALUES plans. The statement is parsed once (values become
// expression trees with parameters) and cloned per execution, which avoids
// re-lexing and re-parsing the SQL for every row.

type insertPlan struct {
	name     string
	colNames []string
	rows     [][]qexpr
	ignore   bool
	replace  bool
	fail     bool
	rollback bool
	// simple plans hold only literals and parameters, so binding needs no
	// expression clone: vals is reused for every execution.
	simple   bool
	vals     [][]planValue
	maxParam int
}

// planValue is one value of a simple INSERT row: a literal, or the argument at
// idx (1 based).
type planValue struct {
	v     Value
	idx   int
	param bool
}

func cloneInsertPlan(p *insertPlan) *insertPlan {
	c := *p
	c.colNames = append([]string(nil), p.colNames...)
	c.rows = make([][]qexpr, len(p.rows))
	for i, row := range p.rows {
		c.rows[i] = make([]qexpr, len(row))
		for j, e := range row {
			c.rows[i][j] = cloneExpr(e)
		}
	}
	return &c
}

// parseInsertPlan parses a simple INSERT ... VALUES statement. It reports
// ok=false for other forms, which keep the text path.
func parseInsertPlan(sql string) (*insertPlan, bool, error) {
	s := sql
	if _, _, err := splitInsertUpsert(s); err != nil {
		return nil, false, nil
	}
	if up, _, err := splitInsertUpsert(s); err == nil && up != s {
		return nil, false, nil
	}
	i := skipSpace(s, 0)
	if !hasWordAt(s, i, "INSERT") {
		return nil, false, nil
	}
	i = skipSpace(s, i+6)
	p := &insertPlan{}
	if hasWordAt(s, i, "OR") {
		i = skipSpace(s, i+2)
		switch {
		case hasWordAt(s, i, "IGNORE"):
			p.ignore = true
			i = skipSpace(s, i+6)
		case hasWordAt(s, i, "REPLACE"):
			p.replace = true
			i = skipSpace(s, i+7)
		case hasWordAt(s, i, "ABORT"):
			i = skipSpace(s, i+5)
		case hasWordAt(s, i, "FAIL"):
			p.fail = true
			i = skipSpace(s, i+4)
		case hasWordAt(s, i, "ROLLBACK"):
			p.rollback = true
			i = skipSpace(s, i+8)
		default:
			return nil, false, nil
		}
	}
	if !hasWordAt(s, i, "INTO") {
		return nil, false, nil
	}
	i = skipSpace(s, i+4)
	name, i, err := scanName(s, i)
	if err != nil || name == "" {
		return nil, false, nil
	}
	p.name = name
	i = skipSpace(s, i)
	if i < len(s) && s[i] == '(' {
		var body string
		body, i, err = scanParen(s, i)
		if err != nil {
			return nil, false, nil
		}
		for _, part := range splitTopLevel(body) {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			n, _, e := scanName(part, 0)
			if e != nil {
				return nil, false, nil
			}
			p.colNames = append(p.colNames, n)
		}
		i = skipSpace(s, i)
	}
	if !hasWordAt(s, i, "VALUES") {
		return nil, false, nil
	}
	i = skipSpace(s, i+6)
	nextParam := 0
	for {
		i = skipSpace(s, i)
		if i >= len(s) || s[i] != '(' {
			return nil, false, fmt.Errorf("%w: expected a value list", ErrSyntax)
		}
		var body string
		body, i, err = scanParen(s, i)
		if err != nil {
			return nil, false, err
		}
		var row []qexpr
		for _, part := range splitTopLevel(body) {
			e, err := parseExprText(strings.TrimSpace(part))
			if err != nil {
				return nil, false, err
			}
			// Each value list is lexed on its own, so number the parameters
			// across the whole statement here.
			numberParams(e, &nextParam)
			row = append(row, e)
		}
		p.rows = append(p.rows, row)
		simple := true
		rowVals := make([]planValue, len(row))
		for k, e := range row {
			switch x := e.(type) {
			case *qlit:
				rowVals[k] = planValue{v: x.v}
			case *qparam:
				rowVals[k] = planValue{param: true, idx: x.idx}
			default:
				simple = false
			}
		}
		if len(p.vals) > 0 && !simple {
			p.simple = false
		}
		if len(p.rows) == 1 {
			p.simple = simple
		}
		if simple {
			p.vals = append(p.vals, rowVals)
		} else {
			p.simple = false
		}
		i = skipSpace(s, i)
		if i < len(s) && s[i] == ',' {
			i++
			continue
		}
		break
	}
	p.maxParam = nextParam
	return p, true, nil
}

func (db *DB) cachedInsertPlan(sql string) (*insertPlan, bool, error) {
	db.dmlMu.Lock()
	if p, ok := db.insertPlans[sql]; ok {
		if p.simple {
			// A simple plan is immutable, so every execution can share it.
			db.dmlMu.Unlock()
			return p, true, nil
		}
		cp := cloneInsertPlan(p)
		db.dmlMu.Unlock()
		return cp, true, nil
	}
	db.dmlMu.Unlock()
	p, ok, err := parseInsertPlan(sql)
	if err != nil || !ok {
		return nil, ok, err
	}
	db.dmlMu.Lock()
	if db.insertPlans == nil || len(db.insertPlans) >= dmlPlanCacheLimit {
		db.insertPlans = make(map[string]*insertPlan)
	}
	db.insertPlans[sql] = cloneInsertPlan(p)
	db.dmlMu.Unlock()
	return p, true, nil
}

func bindInsertPlan(p *insertPlan, args []any) error {
	b, err := newParamBindings(args)
	if err != nil {
		return err
	}
	max := 0
	for _, row := range p.rows {
		for _, e := range row {
			m, err := bindParams(e, b)
			if err != nil {
				return err
			}
			if m > max {
				max = m
			}
		}
	}
	return checkParamCount(max, len(args))
}

// execParamInsert runs a cached INSERT plan on a transaction.
func (t *Tx) execParamInsert(sql string, args []any) (Result, bool, error) {
	p, ok, err := t.db.cachedInsertPlan(sql)
	if err != nil || !ok {
		return Result{}, ok, err
	}
	if p.simple {
		if err := checkParamCount(p.maxParam, len(args)); err != nil {
			return Result{}, true, err
		}
	} else if err := bindInsertPlan(p, args); err != nil {
		return Result{}, true, err
	}
	tab, ok := t.tables[foldName(p.name)]
	if !ok {
		return Result{}, true, fmt.Errorf("%w: %s", ErrNoTable, p.name)
	}
	if tab.Module != "" {
		// A virtual table is written through its module: the text path rewrites the
		// statement, so leave the insert to it rather than writing page 0.
		return Result{}, false, nil
	}
	if err := t.prepareReturning(tab); err != nil {
		return Result{}, true, err
	}
	var total, last int64
	// The value and presence buffers are reused for every row; Insert copies
	// the values it keeps.
	if cap(t.insVals) < len(tab.Columns) {
		t.insVals = make([]Value, len(tab.Columns))
		t.insPresent = make([]bool, len(tab.Columns))
	}
	vals := t.insVals[:len(tab.Columns)]
	present := t.insPresent[:len(tab.Columns)]
	if p.simple {
		// Map each value of the row to its column once.
		width := 0
		if len(p.vals) > 0 {
			width = len(p.vals[0])
		}
		if cap(t.insTargets) < width {
			t.insTargets = make([]int, width)
		}
		targets := t.insTargets[:width]
		for k := 0; k < width; k++ {
			if len(p.colNames) == 0 {
				if width != len(tab.Columns) {
					return Result{}, true, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, width, len(tab.Columns))
				}
				targets[k] = k
			} else {
				if width != len(p.colNames) {
					return Result{}, true, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, width, len(p.colNames))
				}
				ci := columnIndex(tab, p.colNames[k])
				if ci < 0 {
					return Result{}, true, fmt.Errorf("%w: no such column: %s", ErrNoTable, p.colNames[k])
				}
				targets[k] = ci
			}
		}
		for _, row := range p.vals {
			// The row's text arguments share one buffer, which the next row
			// resets; everything that keeps a value copies it first.
			t.argText = t.argText[:0]
			for k := range vals {
				vals[k] = Null()
				present[k] = false
			}
			for k, pv := range row {
				v := pv.v
				if pv.param {
					v, err = t.argValue(args[pv.idx-1])
					if err != nil {
						return Result{}, true, err
					}
				}
				vals[targets[k]] = v
				present[targets[k]] = true
			}
			for k := range vals {
				if !present[k] {
					vals[k] = defaultValue(tab, k)
				}
			}
			t.replace = p.replace
			id, err := t.Insert(p.name, vals...)
			t.replace = false
			if err != nil {
				if p.ignore && errors.Is(err, ErrConstraint) {
					continue
				}
				if p.rollback {
					_ = t.Rollback()
					return Result{}, true, err
				}
				if p.fail {
					return Result{RowsAffected: total, LastInsertRowid: last}, true, err
				}
				return Result{}, true, err
			}
			total++
			last = id
		}
		return Result{RowsAffected: total, LastInsertRowid: last}, true, nil
	}
	for _, row := range p.rows {
		for k := range vals {
			vals[k] = Null()
			present[k] = false
		}
		if len(p.colNames) == 0 {
			if len(row) != len(tab.Columns) {
				return Result{}, true, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(row), len(tab.Columns))
			}
			for k, e := range row {
				v, err := e.eval(0, nil)
				if err != nil {
					return Result{}, true, err
				}
				vals[k] = v
				present[k] = true
			}
		} else {
			if len(row) != len(p.colNames) {
				return Result{}, true, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(row), len(p.colNames))
			}
			for k, e := range row {
				ci := columnIndex(tab, p.colNames[k])
				if ci < 0 {
					return Result{}, true, fmt.Errorf("%w: no such column: %s", ErrNoTable, p.colNames[k])
				}
				v, err := e.eval(0, nil)
				if err != nil {
					return Result{}, true, err
				}
				vals[ci] = v
				present[ci] = true
			}
		}
		for k := range vals {
			if !present[k] {
				vals[k] = defaultValue(tab, k)
			}
		}
		t.replace = p.replace
		id, err := t.Insert(p.name, vals...)
		t.replace = false
		if err != nil {
			if p.ignore && errors.Is(err, ErrConstraint) {
				continue
			}
			if p.rollback {
				_ = t.Rollback()
				return Result{}, true, err
			}
			if p.fail {
				return Result{RowsAffected: total, LastInsertRowid: last}, true, err
			}
			return Result{}, true, err
		}
		total++
		last = id
	}
	return Result{RowsAffected: total, LastInsertRowid: last}, true, nil
}

// paramInsertStatement reports whether sql is an INSERT with placeholders that
// the plan cache can run.
func paramInsertStatement(db *DB, sql string, args []any) bool {
	if len(args) == 0 {
		return false
	}
	if db.stmtParamKind(sql)&kindParamInsert == 0 {
		return false
	}
	// The value lists are parsed separately, so a repeated named parameter
	// would not keep one index. The text path binds it correctly.
	return db.stmtParamKind(sql)&kindNamedParam == 0
}
