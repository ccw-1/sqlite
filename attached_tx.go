package sqlite

import "fmt"

func (db *DB) attachedWrite(ad *DB, stmt string) (Result, error) {
	if db.attachedTxs == nil {
		db.attachedTxs = make(map[*DB]*Tx)
	}
	tx := db.attachedTxs[ad]
	if tx == nil {
		var err error
		tx, err = ad.Begin()
		if err != nil {
			return Result{}, err
		}
		db.attachedTxs[ad] = tx
		if db.sqlTx != nil {
			for _, sp := range db.sqlTx.savepoints {
				if err := tx.savepoint(sp.name); err != nil {
					_ = tx.Rollback()
					delete(db.attachedTxs, ad)
					return Result{}, err
				}
			}
		}
	}
	return tx.Exec(stmt)
}

func (db *DB) rollbackAttached() error {
	var first error
	for ad, tx := range db.attachedTxs {
		if err := tx.Rollback(); err != nil && first == nil {
			first = err
		}
		delete(db.attachedTxs, ad)
	}
	return first
}

func (db *DB) commitAttached() error {
	for ad, tx := range db.attachedTxs {
		if err := tx.Commit(); err != nil {
			// Roll back the rest; the committed files cannot be undone here.
			for oad, otx := range db.attachedTxs {
				if oad != ad {
					_ = otx.Rollback()
				}
				delete(db.attachedTxs, oad)
			}
			return err
		}
		delete(db.attachedTxs, ad)
	}
	return nil
}

func (db *DB) attachedTx(ad *DB) *Tx {
	if db.attachedTxs == nil {
		return nil
	}
	return db.attachedTxs[ad]
}

func (db *DB) attachedRelationRows(ad *DB, table, alias string, offset int) (joinTable, error) {
	atx := db.attachedTx(ad)
	if atx == nil {
		return joinTable{}, fmt.Errorf("no attached transaction")
	}
	tab := atx.tables[foldName(table)]
	if tab == nil {
		if v := atx.views[foldName(table)]; v != nil {
			r, err := atx.Query(v.Text)
			if err != nil {
				return joinTable{}, err
			}
			names := append([]string(nil), r.Columns()...)
			var rows [][]Value
			for r.Next() {
				rows = append(rows, append([]Value(nil), r.Values()...))
			}
			err = r.Err()
			r.Close()
			if err != nil {
				return joinTable{}, err
			}
			return joinTable{rows: rows, names: names, alias: alias, offset: offset}, nil
		}
		return joinTable{}, fmt.Errorf("%w: %s", ErrNoTable, table)
	}
	names := make([]string, len(tab.Columns))
	for i, c := range tab.Columns {
		names[i] = c.Name
	}
	var rows [][]Value
	if err := atx.scanRows(tab, func(rowid int64, vals []Value) error {
		vals = append([]Value(nil), vals...)
		if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) {
			vals[tab.RowidAlias] = Int(rowid)
		}
		rows = append(rows, vals)
		return nil
	}); err != nil {
		return joinTable{}, err
	}
	return joinTable{rows: rows, names: names, alias: alias, offset: offset}, nil
}
