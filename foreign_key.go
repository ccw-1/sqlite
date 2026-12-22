package sqlite

import (
	"fmt"
)

func (t *Tx) scanRows(tab *Table, fn func(rowid int64, vals []Value) error) error {
	if tab.WithoutRowid {
		return t.w.scanWithoutRowidWrite(tab, func(vals []Value) error { return fn(0, vals) })
	}
	return t.w.scanTable(tab, fn)
}

func rowValuesWithRowid(tab *Table, rowid int64, vals []Value) []Value {
	if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) && vals[tab.RowidAlias].Kind == KindNull {
		out := append([]Value(nil), vals...)
		out[tab.RowidAlias] = Int(rowid)
		return out
	}
	return vals
}

func valuesForColumns(tab *Table, vals []Value, cols []string) ([]Value, bool) {
	out := make([]Value, len(cols))
	for i, name := range cols {
		ci := columnIndex(tab, name)
		if ci < 0 {
			return nil, false
		}
		if ci >= len(vals) {
			out[i] = Null()
		} else {
			out[i] = vals[ci]
		}
	}
	return out, true
}

func (t *Tx) foreignParent(fk ForeignKey) (*Table, []string, error) {
	parent := t.tables[foldName(fk.Table)]
	if parent == nil {
		return nil, nil, fmt.Errorf("%w: foreign key parent %s", ErrNoTable, fk.Table)
	}
	cols := append([]string(nil), fk.Columns...)
	if len(cols) == 0 {
		if parent.RowidAlias >= 0 {
			cols = []string{parent.Columns[parent.RowidAlias].Name}
		} else if len(parent.PKOrder) > 0 {
			cols = append([]string(nil), parent.PKOrder...)
		} else {
			return nil, nil, fmt.Errorf("%w: foreign key parent key for %s", ErrConstraint, parent.Name)
		}
	}
	for _, name := range cols {
		if columnIndex(parent, name) < 0 {
			return nil, nil, fmt.Errorf("%w: foreign key parent column %s.%s", ErrConstraint, parent.Name, name)
		}
	}
	return parent, cols, nil
}

func (t *Tx) checkForeignKeys(tab *Table, vals []Value) error {
	if t.db.foreignKeys == 0 {
		return nil
	}
	for _, fk := range tab.ForeignKeys {
		if fk.Deferred || t.deferAllFK {
			continue
		}
		if err := t.checkOneForeignKey(tab, fk, vals); err != nil {
			return err
		}
	}
	return nil
}

func (t *Tx) checkOneForeignKey(tab *Table, fk ForeignKey, vals []Value) error {
	child, ok := valuesForColumns(tab, vals, fk.ChildColumns)
	if !ok {
		return fmt.Errorf("%w: foreign key child columns on %s", ErrConstraint, tab.Name)
	}
	for _, v := range child {
		if v.Kind == KindNull {
			return nil
		}
	}
	parent, cols, err := t.foreignParent(fk)
	if err != nil {
		return err
	}
	found := false
	err = t.scanRows(parent, func(rowid int64, pvals []Value) error {
		pvals = rowValuesWithRowid(parent, rowid, pvals)
		key, ok := valuesForColumns(parent, pvals, cols)
		if !ok {
			return fmt.Errorf("%w: foreign key parent columns", ErrConstraint)
		}
		if len(key) != len(child) {
			return nil
		}
		for i := range key {
			if compareValues(key[i], child[i]) != 0 {
				return nil
			}
		}
		found = true
		return nil
	})
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: FOREIGN KEY constraint failed: %s", ErrConstraint, tab.Name)
	}
	return nil
}

func (t *Tx) checkDeferredForeignKeys() error {
	if t.db.foreignKeys == 0 {
		return nil
	}
	for _, tab := range t.tables {
		for _, fk := range tab.ForeignKeys {
			if !fk.Deferred && !t.deferAllFK {
				continue
			}
			if tab.WithoutRowid {
				if err := t.w.scanWithoutRowidWrite(tab, func(vals []Value) error {
					return t.checkOneForeignKey(tab, fk, vals)
				}); err != nil {
					return err
				}
			} else if err := t.w.scanTable(tab, func(_ int64, vals []Value) error {
				return t.checkOneForeignKey(tab, fk, vals)
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *Tx) handleParentDelete(tab *Table, rowid int64, oldVals []Value) error {
	if t.db.foreignKeys == 0 {
		return nil
	}
	for _, child := range t.tables {
		if child == tab {
			continue
		}
		for _, fk := range child.ForeignKeys {
			if foldName(fk.Table) != foldName(tab.Name) {
				continue
			}
			parent, cols, err := t.foreignParent(fk)
			if err != nil {
				return err
			}
			oldKey, ok := valuesForColumns(parent, rowValuesWithRowid(parent, rowid, oldVals), cols)
			if !ok || len(oldKey) != len(fk.ChildColumns) {
				continue
			}
			action := fk.OnDelete
			if action == "" {
				action = "NO ACTION"
			}
			var deletes []fkChange
			var updates []fkChange
			err = t.scanRows(child, func(cid int64, cvals []Value) error {
				key, ok := valuesForColumns(child, cvals, fk.ChildColumns)
				if !ok || len(key) != len(oldKey) || !equalValues(key, oldKey) {
					return nil
				}
				switch action {
				case "CASCADE":
					deletes = append(deletes, fkChange{rowid: cid, old: append([]Value(nil), cvals...)})
				case "SET NULL", "SET DEFAULT":
					newVals := append([]Value(nil), cvals...)
					for _, name := range fk.ChildColumns {
						ci := columnIndex(child, name)
						if ci < 0 {
							return fmt.Errorf("%w: foreign key child column %s", ErrConstraint, name)
						}
						if action == "SET NULL" {
							newVals[ci] = Null()
						} else {
							newVals[ci] = defaultValue(child, ci)
						}
					}
					updates = append(updates, fkChange{rowid: cid, old: append([]Value(nil), cvals...), new: newVals})
				default:
					if fk.Deferred || t.deferAllFK {
						return nil
					}
					return fmt.Errorf("%w: FOREIGN KEY constraint failed: %s references %s", ErrConstraint, child.Name, parent.Name)
				}
				return nil
			})
			if err != nil {
				return err
			}
			for _, d := range deletes {
				if child.WithoutRowid {
					err = t.deleteWithoutRowid(child, d.old)
				} else {
					err = t.delete(child.Name, d.rowid)
				}
				if err != nil {
					return err
				}
			}
			for _, u := range updates {
				if child.WithoutRowid {
					err = t.updateWithoutRowid(child, u.old, u.new)
				} else {
					err = t.updateRow(child.Name, u.rowid, u.rowid, u.new)
				}
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (t *Tx) handleParentUpdate(tab *Table, oldRowid int64, oldVals []Value, newRowid int64, newVals []Value) error {
	if t.db.foreignKeys == 0 {
		return nil
	}
	for _, child := range t.tables {
		if child == tab {
			continue
		}
		for _, fk := range child.ForeignKeys {
			if foldName(fk.Table) != foldName(tab.Name) {
				continue
			}
			parent, cols, err := t.foreignParent(fk)
			if err != nil {
				return err
			}
			oldKey, oldOK := valuesForColumns(parent, rowValuesWithRowid(parent, oldRowid, oldVals), cols)
			newKey, newOK := valuesForColumns(parent, rowValuesWithRowid(parent, newRowid, newVals), cols)
			if !oldOK || !newOK || len(oldKey) != len(newKey) || equalValues(oldKey, newKey) {
				continue
			}
			action := fk.OnUpdate
			if action == "" {
				action = "NO ACTION"
			}
			var updates []fkChange
			err = t.scanRows(child, func(cid int64, cvals []Value) error {
				key, ok := valuesForColumns(child, cvals, fk.ChildColumns)
				if !ok || len(key) != len(oldKey) || !equalValues(key, oldKey) {
					return nil
				}
				switch action {
				case "CASCADE", "SET NULL", "SET DEFAULT":
					nv := append([]Value(nil), cvals...)
					for i, name := range fk.ChildColumns {
						ci := columnIndex(child, name)
						if ci < 0 {
							return fmt.Errorf("%w: foreign key child column %s", ErrConstraint, name)
						}
						switch action {
						case "CASCADE":
							nv[ci] = newKey[i]
						case "SET NULL":
							nv[ci] = Null()
						default:
							nv[ci] = defaultValue(child, ci)
						}
					}
					updates = append(updates, fkChange{rowid: cid, old: append([]Value(nil), cvals...), new: nv})
				default:
					if fk.Deferred || t.deferAllFK {
						return nil
					}
					return fmt.Errorf("%w: FOREIGN KEY constraint failed: %s references %s", ErrConstraint, child.Name, parent.Name)
				}
				return nil
			})
			if err != nil {
				return err
			}
			for _, u := range updates {
				if child.WithoutRowid {
					err = t.updateWithoutRowid(child, u.old, u.new)
				} else {
					err = t.updateRow(child.Name, u.rowid, u.rowid, u.new)
				}
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

type fkChange struct {
	rowid int64
	old   []Value
	new   []Value
}

func equalValues(a, b []Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if compareValues(a[i], b[i]) != 0 {
			return false
		}
	}
	return true
}

func defaultValue(tab *Table, ci int) Value {
	if ci < 0 || ci >= len(tab.Columns) || tab.Columns[ci].Default == "" {
		return Null()
	}
	e, err := parseExprText(tab.Columns[ci].Default)
	if err != nil {
		return Null()
	}
	if err := resolveExpr(e, tab); err != nil {
		return Null()
	}
	v, err := e.eval(0, nil)
	if err != nil {
		return Null()
	}
	return v
}
