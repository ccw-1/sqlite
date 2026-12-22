package sqlite

import (
	"fmt"
	"strings"
)

func splitReturning(sql string) (dml, returning string, ok bool) {
	depth := 0
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if c == '\'' || c == '"' || c == '`' || c == '[' {
			q := c
			close := q
			if q == '[' {
				close = ']'
			}
			i++
			for i < len(sql) {
				if sql[i] == close {
					if q != '[' && i+1 < len(sql) && sql[i+1] == close {
						i += 2
						continue
					}
					break
				}
				i++
			}
			continue
		}
		if c == '(' {
			depth++
			continue
		}
		if c == ')' {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth == 0 && hasWordAt(sql, i, "RETURNING") {
			return strings.TrimSpace(sql[:i]), strings.TrimSpace(sql[i+9:]), true
		}
	}
	return sql, "", false
}

func (t *Tx) prepareReturning(tab *Table) error {
	if t.returningText == "" || t.retPrepared {
		return nil
	}
	t.retTab = tab
	for _, part := range splitTopLevel(t.returningText) {
		if strings.TrimSpace(part) == "*" {
			for i, c := range tab.Columns {
				t.retExprs = append(t.retExprs, &qcol{name: c.Name, idx: i})
				t.retCols = append(t.retCols, c.Name)
			}
			continue
		}
		it, err := parseSelectItem(part)
		if err != nil {
			return err
		}
		if err := resolveExpr(it.expr, tab); err != nil {
			return err
		}
		t.retExprs = append(t.retExprs, it.expr)
		name := it.label
		if name == "" {
			name = it.name
		}
		t.retCols = append(t.retCols, name)
	}
	t.retPrepared = true
	return nil
}

func (t *Tx) addReturning(rowid int64, vals []Value) error {
	if len(t.retExprs) == 0 || t.suppressReturning {
		return nil
	}
	if tab := t.retTab; tab != nil && tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) && vals[tab.RowidAlias].Kind == KindNull {
		vals = append([]Value(nil), vals...)
		vals[tab.RowidAlias] = Int(rowid)
	}
	row := make([]Value, len(t.retExprs))
	for i, e := range t.retExprs {
		v, err := e.eval(rowid, vals)
		if err != nil {
			return err
		}
		row[i] = v
	}
	t.retRows = append(t.retRows, row)
	return nil
}

func (db *DB) queryReturning(sql string, args []any) (*Rows, error) {
	dml, ret, ok := splitReturning(sql)
	if !ok {
		return nil, fmt.Errorf("%w: RETURNING", ErrSyntax)
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	tx.returningText = ret
	// The parameters are bound, not spliced into the text, so a prepared
	// statement reuses its plan.
	_, err = tx.ExecArgs(dml, args...)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Rows{cols: tx.retCols, data: tx.retRows}, nil
}
