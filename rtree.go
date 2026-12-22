package sqlite

import (
	"fmt"
	"strings"
)

// rtreeColumnDefs parses the column list of an rtree or rtree_i32 module.
func rtreeColumnDefs(args string) ([]Column, error) {
	parts := splitTopLevel(args)
	if len(parts) < 3 || (len(parts)-1)%2 != 0 {
		return nil, fmt.Errorf("%w: rtree columns", ErrSyntax)
	}
	cols := make([]Column, 0, len(parts))
	for i, part := range parts {
		name, _, err := scanName(strings.TrimSpace(part), 0)
		if err != nil || name == "" {
			return nil, fmt.Errorf("%w: rtree column name", ErrSyntax)
		}
		typ := "REAL"
		if i == 0 {
			typ = "INTEGER"
		}
		cols = append(cols, Column{Name: name, Type: typ})
	}
	return cols, nil
}

func rtreeShadowName(name string) string { return name + "_data" }

func rtreeShadowSQL(name string, cols []Column, integer bool) string {
	var b strings.Builder
	b.WriteString("CREATE TABLE ")
	b.WriteString(quoteIdent(rtreeShadowName(name)))
	b.WriteString("(")
	for i, c := range cols {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(quoteIdent(c.Name))
		b.WriteString(" ")
		switch {
		case i == 0:
			b.WriteString("INTEGER PRIMARY KEY")
		case integer:
			b.WriteString("INT")
		default:
			b.WriteString("REAL")
		}
	}
	b.WriteString(")")
	return b.String()
}

func (db *DB) rtreeDMLTarget(stmt string) (string, bool, error) {
	name, _, _, ok := zipDMLTarget(stmt)
	if !ok {
		return "", false, nil
	}
	tab, err := db.tableLookup(name)
	if err != nil || !tab.Virtual || (tab.Module != "rtree" && tab.Module != "rtree_i32") {
		return "", false, nil
	}
	if shadow, err := db.tableLookup(rtreeShadowName(tab.Name)); err != nil || shadow == nil {
		if node, nerr := db.tableLookup(rtreeNodeShadowName(tab.Name)); nerr == nil && node != nil {
			return "", false, fmt.Errorf("%w: writing an rtree table created by C SQLite", ErrUnsupported)
		}
		return "", false, nil
	}
	return rtreeShadowName(tab.Name), true, nil
}

func (t *Tx) rtreeDMLTarget(stmt string) (string, bool, error) {
	name, _, _, ok := zipDMLTarget(stmt)
	if !ok {
		return "", false, nil
	}
	tab := t.tables[foldName(name)]
	if tab == nil || !tab.Virtual || (tab.Module != "rtree" && tab.Module != "rtree_i32") {
		return "", false, nil
	}
	if shadow := t.tables[foldName(rtreeShadowName(tab.Name))]; shadow == nil {
		if node := t.tables[foldName(rtreeNodeShadowName(tab.Name))]; node != nil {
			return "", false, fmt.Errorf("%w: writing an rtree table created by C SQLite", ErrUnsupported)
		}
		return "", false, nil
	}
	return rtreeShadowName(tab.Name), true, nil
}

func (db *DB) rtreeRelation(tab *Table, q *selectQuery) ([]string, [][]Value, error) {
	shadow, err := db.tableLookup(rtreeShadowName(tab.Name))
	if err != nil || shadow == nil {
		// A table written by C SQLite has node blobs instead of the flat
		// shadow table this engine creates.
		if node, nerr := db.tableLookup(rtreeNodeShadowName(tab.Name)); nerr == nil && node != nil {
			db.rtreePrune.pruned = false
			if box := rtreeQueryBox(q, tab); box != nil {
				names, rows, _, err := db.rtreeNodeRelationPruned(tab, box)
				if err == nil {
					return names, rows, nil
				}
			}
			return db.rtreeNodeRelation(tab)
		}
		return nil, nil, fmt.Errorf("%w: %s", ErrNoTable, rtreeShadowName(tab.Name))
	}
	names := make([]string, len(tab.Columns))
	for i, c := range tab.Columns {
		names[i] = c.Name
	}
	var rows [][]Value
	err = db.scanTable(shadow, func(rowid int64, vals []Value) error {
		vals = append([]Value(nil), vals...)
		if shadow.RowidAlias >= 0 && shadow.RowidAlias < len(vals) {
			vals[shadow.RowidAlias] = Int(rowid)
		}
		if tab.Module == "rtree" {
			for i := 1; i < len(vals); i++ {
				if vals[i].Kind != KindNull {
					f, _ := valueFloat(vals[i])
					vals[i] = Float(f)
				}
			}
		}
		rows = append(rows, vals)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return names, rows, nil
}
