package sqlite

import (
	"fmt"
	"strings"
)

func isCreateTableAs(sql string) bool {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "CREATE") {
		return false
	}
	i = skipSpace(sql, i+6)
	if hasWordAt(sql, i, "TABLE") {
	} else {
		return false
	}
	i = skipSpace(sql, i+5)
	if hasWordAt(sql, i, "IF") {
		i = skipSpace(sql, i+2)
		if hasWordAt(sql, i, "NOT") {
			i = skipSpace(sql, i+3)
		}
		if hasWordAt(sql, i, "EXISTS") {
			i = skipSpace(sql, i+6)
		}
	}
	_, i, err := scanName(sql, i)
	if err != nil {
		return false
	}
	return hasWordAt(sql, skipSpace(sql, i), "AS")
}

func parseCreateTableAs(sql string) (name string, ifNotExists bool, source string, err error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "CREATE") {
		return "", false, "", fmt.Errorf("%w: expected CREATE", ErrSyntax)
	}
	i = skipSpace(sql, i+6)
	if !hasWordAt(sql, i, "TABLE") {
		return "", false, "", fmt.Errorf("%w: expected TABLE", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	if hasWordAt(sql, i, "IF") {
		i = skipSpace(sql, i+2)
		if !hasWordAt(sql, i, "NOT") || !hasWordAt(sql, skipSpace(sql, i+3), "EXISTS") {
			return "", false, "", fmt.Errorf("%w: expected IF NOT EXISTS", ErrSyntax)
		}
		ifNotExists = true
		i = skipSpace(sql, i+3)
		i = skipSpace(sql, i+6)
	}
	name, i, err = scanName(sql, i)
	if err != nil {
		return "", false, "", err
	}
	i = skipSpace(sql, i)
	if !hasWordAt(sql, i, "AS") {
		return "", false, "", fmt.Errorf("%w: expected AS", ErrSyntax)
	}
	source = strings.TrimSpace(sql[skipSpace(sql, i+2):])
	if source == "" {
		return "", false, "", fmt.Errorf("%w: CREATE TABLE AS needs a query", ErrSyntax)
	}
	return name, ifNotExists, source, nil
}

func (db *DB) CreateTableAs(sql string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.CreateTableAs(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) CreateTableAs(sql string) error {
	name, ifNotExists, source, err := parseCreateTableAs(sql)
	if err != nil {
		return err
	}
	if t.tables[foldName(name)] != nil || t.views[foldName(name)] != nil {
		if ifNotExists {
			return nil
		}
		return fmt.Errorf("%w: table %s already exists", ErrConstraint, name)
	}
	r, err := t.Query(source)
	if err != nil {
		return err
	}
	cols := append([]string(nil), r.Columns()...)
	var rows [][]Value
	for r.Next() {
		rows = append(rows, append([]Value(nil), r.Values()...))
	}
	if err := r.Err(); err != nil {
		r.Close()
		return err
	}
	r.Close()
	var defs []string
	for i, c := range cols {
		if c == "" {
			c = fmt.Sprintf("column%d", i+1)
		}
		var typ string
		if len(rows) > 0 && i < len(rows[0]) {
			switch rows[0][i].Kind {
			case KindInt:
				typ = " INT"
			case KindFloat:
				typ = " REAL"
			case KindText:
				typ = " TEXT"
			case KindBlob:
				typ = " BLOB"
			}
		}
		defs = append(defs, quoteIdent(c)+typ)
	}
	createSQL := "CREATE TABLE " + quoteIdent(name) + " (" + strings.Join(defs, ", ") + ")"
	if _, err := t.createTable(createSQL); err != nil {
		return err
	}
	for _, row := range rows {
		if len(row) != len(cols) {
			return fmt.Errorf("%w: CREATE TABLE AS row width", ErrConstraint)
		}
		if _, err := t.Insert(name, row...); err != nil {
			return err
		}
	}
	return nil
}
