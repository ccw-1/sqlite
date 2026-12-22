package sqlite

import (
	"fmt"
	"strings"
	"time"
)

func isMasterDML(stmt string) bool {
	name, _, _, ok := zipDMLTarget(stmt)
	return ok && isMainSchemaName(name)
}

func (db *DB) execMasterDML(stmt string) (Result, error) {
	tx, err := db.Begin()
	if err != nil {
		return Result{}, err
	}
	res, err := tx.execMasterDML(stmt)
	if err != nil {
		tx.Rollback()
		return res, err
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	return res, nil
}

func (t *Tx) execMasterDML(stmt string) (Result, error) {
	tmp, err := t.db.ensureTemp()
	if err != nil {
		return Result{}, err
	}
	name := fmt.Sprintf("__schema_op_%d", time.Now().UnixNano())
	if _, err := tmp.Exec("CREATE TABLE " + quoteIdent(name) + "(rid INTEGER PRIMARY KEY, type TEXT, name TEXT, tbl_name TEXT, rootpage INT, sql TEXT)"); err != nil {
		return Result{}, err
	}
	defer tmp.Exec("DROP TABLE " + quoteIdent(name))
	schema := &Table{RowidAlias: -1, ColumnsOK: true}
	schema.RootPage = 1
	type schemaRow struct {
		rid  int64
		vals []Value
	}
	var old []schemaRow
	if err := t.w.scanTable(schema, func(rid int64, vals []Value) error {
		old = append(old, schemaRow{rid: rid, vals: append([]Value(nil), vals...)})
		return nil
	}); err != nil {
		return Result{}, err
	}
	tx, err := tmp.Begin()
	if err != nil {
		return Result{}, err
	}
	for _, row := range old {
		if _, err := tx.Insert(name, Int(row.rid), row.vals[0], row.vals[1], row.vals[2], row.vals[3], row.vals[4]); err != nil {
			tx.Rollback()
			return Result{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	res, err := tmp.Exec(replaceZipTarget(stmt, name))
	if err != nil {
		return res, err
	}
	rows, err := tmp.Query("SELECT rid,type,name,tbl_name,rootpage,sql FROM " + quoteIdent(name) + " ORDER BY rid")
	if err != nil {
		return res, err
	}
	type newRow struct {
		rid  int64
		vals []Value
	}
	var fresh []newRow
	next := int64(1)
	for _, row := range old {
		if row.rid >= next {
			next = row.rid + 1
		}
	}
	for rows.Next() {
		v := rows.Values()
		rid := next
		if len(v) > 0 && v[0].Kind == KindInt && v[0].Int > 0 {
			rid = v[0].Int
			if rid >= next {
				next = rid + 1
			}
		}
		root := Int(0)
		if len(v) > 4 {
			root = v[4]
		}
		var sql Value = Null()
		if len(v) > 5 {
			sql = v[5]
		}
		fresh = append(fresh, newRow{rid: rid, vals: []Value{v[1], v[2], v[3], root, sql}})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return res, err
	}
	for _, row := range old {
		if err := t.w.deleteRow(1, row.rid, schema); err != nil {
			return res, err
		}
	}
	for _, row := range fresh {
		cell, err := t.w.buildLeafCell(row.rid, encodeRecord(row.vals))
		if err != nil {
			return res, err
		}
		if err := t.w.insertTable(1, row.rid, cell); err != nil {
			return res, err
		}
	}
	t.w.hdr.SchemaCookie++
	return res, nil
}

func masterSQLSet(stmt string) bool {
	s := strings.TrimSpace(stmt)
	return hasWordAt(s, 0, "UPDATE") || hasWordAt(s, 0, "DELETE") || hasWordAt(s, 0, "INSERT")
}
