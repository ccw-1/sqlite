package sqlite

import (
	"fmt"
	"strings"
)

type View struct {
	Entry
	Columns     []string
	Text        string
	IfNotExists bool
}

func (db *DB) Views() ([]*View, error) {
	lease1, err := db.readLock()
	if err != nil {
		return nil, err
	}
	defer db.readUnlock(lease1)
	return db.views()
}

func (db *DB) views() ([]*View, error) {
	entries, err := db.entries()
	if err != nil {
		return nil, err
	}
	var out []*View
	for _, e := range entries {
		if e.Type != "view" {
			continue
		}
		v := &View{Entry: e}
		if p, err := parseCreateView(e.SQL); err == nil {
			v.Columns = p.Columns
			v.Text = p.Text
		}
		out = append(out, v)
	}
	return out, nil
}

func parseCreateView(sql string) (*View, error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "CREATE") {
		return nil, fmt.Errorf("%w: expected CREATE", ErrSyntax)
	}
	i = skipSpace(sql, i+6)
	if hasWordAt(sql, i, "TEMP") || hasWordAt(sql, i, "TEMPORARY") {
		return nil, fmt.Errorf("%w: temporary view", ErrUnsupported)
	}
	if !hasWordAt(sql, i, "VIEW") {
		return nil, fmt.Errorf("%w: expected VIEW", ErrSyntax)
	}
	i = skipSpace(sql, i+4)
	ifNotExists := false
	if hasWordAt(sql, i, "IF") {
		i = skipSpace(sql, i+2)
		if !hasWordAt(sql, i, "NOT") {
			return nil, fmt.Errorf("%w: expected NOT", ErrSyntax)
		}
		i = skipSpace(sql, i+3)
		if !hasWordAt(sql, i, "EXISTS") {
			return nil, fmt.Errorf("%w: expected EXISTS", ErrSyntax)
		}
		ifNotExists = true
		i = skipSpace(sql, i+6)
	}
	name, i, err := scanName(sql, i)
	if err != nil {
		return nil, err
	}
	i = skipSpace(sql, i)
	var cols []string
	if i < len(sql) && sql[i] == '(' {
		body, next, err := scanParen(sql, i)
		if err != nil {
			return nil, err
		}
		for _, part := range splitTopLevel(body) {
			n, _, err := scanName(strings.TrimSpace(part), 0)
			if err != nil {
				return nil, err
			}
			cols = append(cols, n)
		}
		i = skipSpace(sql, next)
	}
	if !hasWordAt(sql, i, "AS") {
		return nil, fmt.Errorf("%w: expected AS", ErrSyntax)
	}
	text := strings.TrimSpace(sql[skipSpace(sql, i+2):])
	if !startsWithSelect(text) && !hasWordAt(text, 0, "WITH") && !hasWordAt(text, 0, "VALUES") {
		return nil, fmt.Errorf("%w: view body must be a SELECT", ErrUnsupported)
	}
	return &View{Entry: Entry{Type: "view", Name: name, TblName: name, SQL: sql}, Columns: cols, Text: text, IfNotExists: ifNotExists}, nil
}

func (db *DB) CreateView(sql string) (*View, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	v, err := tx.CreateView(sql)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return v, nil
}

func (t *Tx) CreateView(sql string) (*View, error) {
	v, err := parseCreateView(sql)
	if err != nil {
		return nil, err
	}
	if _, ok := t.tables[foldName(v.Name)]; ok {
		if v.IfNotExists {
			return v, nil
		}
		return nil, fmt.Errorf("%w: object %s already exists", ErrConstraint, v.Name)
	}
	if old := t.views[foldName(v.Name)]; old != nil {
		if v.IfNotExists {
			return old, nil
		}
		return nil, fmt.Errorf("%w: view %s already exists", ErrConstraint, v.Name)
	}
	rec := encodeRecord([]Value{
		{Kind: KindText, Bytes: []byte("view")},
		{Kind: KindText, Bytes: []byte(v.Name)},
		{Kind: KindText, Bytes: []byte(v.Name)},
		{Kind: KindInt, Int: 0},
		{Kind: KindText, Bytes: []byte(sql)},
	})
	rowid, err := t.w.maxRowid(1)
	if err != nil {
		return nil, err
	}
	rowid++
	cell, err := t.w.buildLeafCell(rowid, rec)
	if err != nil {
		return nil, err
	}
	if err := t.w.insertTable(1, rowid, cell); err != nil {
		return nil, err
	}
	t.w.hdr.SchemaCookie++
	t.views[foldName(v.Name)] = v
	return v, nil
}

func (t *Tx) viewLookup(name string) *View {
	return t.views[foldName(name)]
}

func (db *DB) viewLookup(name string) *View {
	vs, err := db.views()
	if err != nil {
		return nil
	}
	want := foldName(name)
	for _, v := range vs {
		if foldName(v.Name) == want {
			return v
		}
	}
	return nil
}

func viewAsTable(v *View) *Table {
	cols := make([]Column, len(v.Columns))
	for i, name := range v.Columns {
		cols[i] = Column{Name: name}
	}
	tab := &Table{Columns: cols, ColumnsOK: true, RowidAlias: -1}
	tab.Name = v.Name
	return tab
}

func (t *Tx) deriveViewColumns(v *View) ([]string, error) {
	if len(v.Columns) > 0 {
		return v.Columns, nil
	}
	q, err := parseSelect(v.Text)
	if err != nil {
		return nil, err
	}
	if len(q.from) > 1 {
		return nil, fmt.Errorf("%w: view columns for a join", ErrUnsupported)
	}
	tab := t.tables[foldName(q.table)]
	if tab == nil {
		return nil, fmt.Errorf("%w: view columns", ErrUnsupported)
	}
	if err := q.resolve(tab); err != nil {
		return nil, err
	}
	names := make([]string, len(q.items))
	for i, it := range q.items {
		names[i] = it.name
	}
	return names, nil
}

func parseDropView(sql string) (name string, ifExists bool, err error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "DROP") {
		return "", false, fmt.Errorf("%w: expected DROP", ErrSyntax)
	}
	i = skipSpace(sql, i+4)
	if !hasWordAt(sql, i, "VIEW") {
		return "", false, fmt.Errorf("%w: expected VIEW", ErrSyntax)
	}
	i = skipSpace(sql, i+4)
	if hasWordAt(sql, i, "IF") {
		i = skipSpace(sql, i+2)
		if !hasWordAt(sql, i, "EXISTS") {
			return "", false, fmt.Errorf("%w: expected EXISTS", ErrSyntax)
		}
		i = skipSpace(sql, i+6)
		ifExists = true
	}
	name, _, err = scanName(sql, i)
	return name, ifExists, err
}

func (db *DB) DropView(sql string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.DropView(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) DropView(sql string) error {
	name, ifExists, err := parseDropView(sql)
	if err != nil {
		return err
	}
	key := foldName(name)
	if _, ok := t.views[key]; !ok {
		if ifExists {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrNoTable, name)
	}
	if err := t.dropSchemaEntry(name, "view"); err != nil {
		return err
	}
	delete(t.views, key)
	t.dropTriggersOn(name)
	t.w.hdr.SchemaCookie++
	return nil
}

func (t *Tx) dropSchemaEntry(name, typ string) error {
	tab := &Table{RowidAlias: -1}
	tab.RootPage = 1
	var found int64
	errFound := fmt.Errorf("found")
	err := t.w.scanTable(tab, func(rowid int64, vals []Value) error {
		if len(vals) < 5 {
			return nil
		}
		if vals[0].Text(EncUTF8) == typ && vals[1].Text(EncUTF8) == name {
			found = rowid
			return errFound
		}
		return nil
	})
	if err != nil && err != errFound {
		return err
	}
	if found == 0 {
		return fmt.Errorf("%w: %s", ErrNoRow, name)
	}
	return t.w.deleteRow(1, found, tab)
}

func (t *Tx) dropTriggersOn(name string) {
	key := foldName(name)
	delete(t.triggersByTable, key)
	kept := t.triggersAll[:0]
	for _, tr := range t.triggersAll {
		if foldName(tr.Table) == key {
			continue
		}
		kept = append(kept, tr)
	}
	t.triggersAll = kept
}

func (db *DB) viewTable(v *View) (*Table, error) {
	if len(v.Columns) == 0 {
		r, err := db.query(v.Text)
		if err != nil {
			return nil, err
		}
		v.Columns = append([]string(nil), r.Columns()...)
		r.Close()
	}
	return viewAsTable(v), nil
}

func runUpdateView(t *Tx, tab *Table, p *updatePlan) (Result, error) {
	v := t.views[foldName(p.table)]
	if v == nil {
		return Result{}, fmt.Errorf("%w: %s", ErrNoTable, p.table)
	}
	if len(t.triggersByTable[foldName(v.Name)]) == 0 {
		return Result{}, fmt.Errorf("%w: cannot modify view %s", ErrUnsupported, v.Name)
	}
	r, err := t.db.query(v.Text)
	if err != nil {
		return Result{}, err
	}
	defer r.Close()
	ts := []joinTable{{tab: tab, offset: 0}}
	for _, c := range p.corr {
		ts[0].extra = append(ts[0].extra, c.placeholder)
	}
	var n int64
	for r.Next() {
		oldVals := append([]Value(nil), r.Values()...)
		if len(p.corr) > 0 {
			extra, err := t.evalCorr(p.corr, ts, oldVals)
			if err != nil {
				return Result{}, err
			}
			oldVals = append(oldVals, extra...)
		}
		if p.where != nil {
			ok, err := p.where.eval(0, oldVals)
			if err != nil {
				return Result{}, err
			}
			if !truth(ok) {
				continue
			}
		}
		newVals := make([]Value, len(tab.Columns))
		copy(newVals, oldVals)
		for _, set := range p.sets {
			if set.idx < 0 || set.idx >= len(newVals) {
				continue
			}
			val, err := set.expr.eval(0, oldVals)
			if err != nil {
				return Result{}, err
			}
			newVals[set.idx] = val
		}
		oldRow := triggerRow(tab, 0, oldVals)
		newRow := triggerRow(tab, 0, newVals)
		if err := t.fireTriggers("INSTEAD OF", "UPDATE", tab, oldRow, newRow, changedColumns(tab, oldRow, newRow)); err != nil {
			if err == errTriggerIgnore {
				continue
			}
			return Result{}, err
		}
		n++
	}
	return Result{RowsAffected: n}, nil
}

func runUpdateViewFrom(t *Tx, tab, src *Table, p *updatePlan) (Result, error) {
	v := t.views[foldName(p.table)]
	if v == nil {
		return Result{}, fmt.Errorf("%w: %s", ErrNoTable, p.table)
	}
	if len(t.triggersByTable[foldName(v.Name)]) == 0 {
		return Result{}, fmt.Errorf("%w: cannot modify view %s", ErrUnsupported, v.Name)
	}
	r, err := t.db.query(v.Text)
	if err != nil {
		return Result{}, err
	}
	defer r.Close()
	var n int64
	for r.Next() {
		oldVals := append([]Value(nil), r.Values()...)
		var chosen []Value
		if err := t.w.scanTable(src, func(sid int64, sv []Value) error {
			if chosen != nil {
				return nil
			}
			svv := append([]Value(nil), sv...)
			if src.RowidAlias >= 0 && src.RowidAlias < len(svv) {
				svv[src.RowidAlias] = Int(sid)
			}
			flat := append(append([]Value(nil), oldVals...), svv...)
			if p.where != nil {
				ok, err := p.where.eval(0, flat)
				if err != nil {
					return err
				}
				if !truth(ok) {
					return nil
				}
			}
			nv := append([]Value(nil), oldVals...)
			for _, set := range p.sets {
				if set.idx < 0 || set.idx >= len(nv) {
					continue
				}
				if set.def {
					nv[set.idx] = defaultValue(tab, set.idx)
					continue
				}
				val, err := set.expr.eval(0, flat)
				if err != nil {
					return err
				}
				nv[set.idx] = val
			}
			chosen = nv
			return nil
		}); err != nil {
			return Result{}, err
		}
		if chosen == nil {
			continue
		}
		oldRow := triggerRow(tab, 0, oldVals)
		newRow := triggerRow(tab, 0, chosen)
		if err := t.fireTriggers("INSTEAD OF", "UPDATE", tab, oldRow, newRow, changedColumns(tab, oldRow, newRow)); err != nil {
			if err == errTriggerIgnore {
				continue
			}
			return Result{}, err
		}
		n++
	}
	return Result{RowsAffected: n}, nil
}

func runDeleteView(t *Tx, tab *Table, p *deletePlan) (Result, error) {
	v := t.views[foldName(p.table)]
	if v == nil {
		return Result{}, fmt.Errorf("%w: %s", ErrNoTable, p.table)
	}
	if len(t.triggersByTable[foldName(v.Name)]) == 0 {
		return Result{}, fmt.Errorf("%w: cannot modify view %s", ErrUnsupported, v.Name)
	}
	r, err := t.db.query(v.Text)
	if err != nil {
		return Result{}, err
	}
	defer r.Close()
	ts := []joinTable{{tab: tab, offset: 0}}
	for _, c := range p.corr {
		ts[0].extra = append(ts[0].extra, c.placeholder)
	}
	var n int64
	for r.Next() {
		oldVals := append([]Value(nil), r.Values()...)
		if len(p.corr) > 0 {
			extra, err := t.evalCorr(p.corr, ts, oldVals)
			if err != nil {
				return Result{}, err
			}
			oldVals = append(oldVals, extra...)
		}
		if p.where != nil {
			ok, err := p.where.eval(0, oldVals)
			if err != nil {
				return Result{}, err
			}
			if !truth(ok) {
				continue
			}
		}
		oldRow := triggerRow(tab, 0, oldVals)
		if err := t.fireTriggers("INSTEAD OF", "DELETE", tab, oldRow, nil, nil); err != nil {
			if err == errTriggerIgnore {
				continue
			}
			return Result{}, err
		}
		n++
	}
	return Result{RowsAffected: n}, nil
}
