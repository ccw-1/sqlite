package sqlite

import (
	"fmt"
	"sort"
	"strings"
)

// bytecodeRelation answers `SELECT * FROM bytecode(SQL)`: the statement's
// instruction stream in this engine's EXPLAIN form. The opcodes are this
// engine's own, not SQLite VDBE bytecode.
func (db *DB) bytecodeRelation(args []qexpr) ([]string, [][]Value, error) {
	if len(args) != 1 {
		return nil, nil, fmt.Errorf("%w: bytecode takes one SQL argument", ErrSyntax)
	}
	v, ok := constantValue(args[0])
	if !ok || v.Kind != KindText {
		return nil, nil, fmt.Errorf("%w: bytecode needs a constant SQL text", ErrSyntax)
	}
	sql := strings.TrimSpace(v.Text(EncUTF8))
	i := skipSpace(sql, 0)
	if hasWordAt(sql, i, "EXPLAIN") {
		return nil, nil, fmt.Errorf("%w: bytecode takes the statement, not an EXPLAIN", ErrSyntax)
	}
	if !(hasWordAt(sql, i, "SELECT") || hasWordAt(sql, i, "VALUES") || hasWordAt(sql, i, "WITH") ||
		hasWordAt(sql, i, "INSERT") || hasWordAt(sql, i, "REPLACE") || hasWordAt(sql, i, "UPDATE") ||
		hasWordAt(sql, i, "DELETE") || hasWordAt(sql, i, "PRAGMA")) {
		return nil, nil, fmt.Errorf("%w: bytecode needs a SQL statement", ErrSyntax)
	}
	rows, err := db.ExplainSQL("EXPLAIN " + sql)
	if err != nil {
		return nil, nil, err
	}
	names := rows.Columns()
	var out [][]Value
	for rows.Next() {
		out = append(out, append([]Value(nil), rows.Values()...))
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	return names, out, nil
}

// stmtRelation answers `SELECT * FROM sqlite_stmt`: the statements this
// connection has parsed, with the column shape of the C shell extension.
//
// The type column uses SQLite's statement numbers (1 SELECT, 2 INSERT,
// 3 UPDATE, 4 DELETE) and is 0 for anything else. ncol is the result column
// count for a SELECT and 0 otherwise.
func (db *DB) stmtRelation() ([]string, [][]Value, error) {
	names := []string{"sql", "ncol", "ro", "type"}
	seen := map[string]bool{}
	var sqls []string
	add := func(sql string) {
		if sql == "" || seen[sql] {
			return
		}
		seen[sql] = true
		sqls = append(sqls, sql)
	}
	db.stmtMu.Lock()
	for sql := range db.stmtCache {
		add(sql)
	}
	db.stmtMu.Unlock()
	db.dmlMu.Lock()
	for sql := range db.insertPlans {
		add(sql)
	}
	for sql := range db.updatePlans {
		add(sql)
	}
	for sql := range db.deletePlans {
		add(sql)
	}
	db.dmlMu.Unlock()
	db.kindMu.Lock()
	for sql := range db.stmtKinds {
		add(sql)
	}
	db.kindMu.Unlock()
	sort.Strings(sqls)
	rows := make([][]Value, 0, len(sqls))
	for _, sql := range sqls {
		typ, ncol, ro := statementShape(db, sql)
		rows = append(rows, []Value{Text(sql), Int(int64(ncol)), Int(int64(ro)), Int(int64(typ))})
	}
	return names, rows, nil
}

// statementShape classifies a statement for sqlite_stmt.
func statementShape(db *DB, sql string) (typ, ncol, ro int) {
	i := skipSpace(sql, 0)
	switch {
	case hasWordAt(sql, i, "SELECT"), hasWordAt(sql, i, "VALUES"), hasWordAt(sql, i, "WITH"):
		typ = 1
	case hasWordAt(sql, i, "INSERT"), hasWordAt(sql, i, "REPLACE"):
		typ = 2
	case hasWordAt(sql, i, "UPDATE"):
		typ = 3
	case hasWordAt(sql, i, "DELETE"):
		typ = 4
	}
	if typ == 1 {
		ro = 1
		if q, err := parseSelect(sql); err == nil {
			ncol = len(q.items)
		}
	}
	return typ, ncol, ro
}
