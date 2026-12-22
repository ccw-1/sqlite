package sqlite

import (
	"encoding/binary"
	"fmt"
	"strings"
)

func parseDropObject(sql, kind string) (name string, ifExists bool, err error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "DROP") {
		return "", false, fmt.Errorf("%w: expected DROP", ErrSyntax)
	}
	i = skipSpace(sql, i+4)
	if !hasWordAt(sql, i, kind) {
		return "", false, fmt.Errorf("%w: expected DROP %s", ErrSyntax, kind)
	}
	i = skipSpace(sql, i+len(kind))
	if hasWordAt(sql, i, "IF") {
		i = skipSpace(sql, i+2)
		if !hasWordAt(sql, i, "EXISTS") {
			return "", false, fmt.Errorf("%w: expected IF EXISTS", ErrSyntax)
		}
		ifExists = true
		i = skipSpace(sql, i+6)
	}
	name, i, err = scanName(sql, i)
	if err != nil {
		return "", false, err
	}
	i = skipSpace(sql, i)
	if i < len(sql) && sql[i] == ';' {
		i++
	}
	if i < len(sql) {
		return "", false, fmt.Errorf("%w: trailing DROP text", ErrSyntax)
	}
	return name, ifExists, nil
}

func (db *DB) DropTable(sql string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.DropTable(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) DropTable(sql string) error {
	name, ifExists, err := parseDropObject(sql, "TABLE")
	if err != nil {
		return err
	}
	key := foldName(name)
	tab, ok := t.tables[key]
	if !ok {
		if v := t.views[key]; v != nil {
			return fmt.Errorf("%w: %s is a view", ErrUnsupported, name)
		}
		if ifExists {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrNoTable, name)
	}
	for _, idx := range append([]*Index(nil), t.indexesByTable[key]...) {
		if err := t.w.freeIndexTree(idx.RootPage); err != nil {
			return err
		}
		if idx.Name != "" {
			_ = t.dropSchemaEntry(idx.Name, "index")
		}
		delete(t.indexesByTable, key)
	}
	if !tab.Virtual {
		if tab.WithoutRowid {
			if err := t.w.freeIndexTree(tab.RootPage); err != nil {
				return err
			}
		} else {
			if err := t.w.freeTableTree(tab.RootPage); err != nil {
				return err
			}
		}
	}
	_ = t.dropSchemaEntry(tab.Name, "table")
	t.dropTriggersOn(tab.Name)
	if seq := t.tables[foldName("sqlite_sequence")]; seq != nil {
		var ids []int64
		_ = t.w.scanTable(seq, func(id int64, vals []Value) error {
			if len(vals) > 0 && vals[0].Text(EncUTF8) == tab.Name {
				ids = append(ids, id)
			}
			return nil
		})
		for _, id := range ids {
			_ = t.w.deleteRow(seq.RootPage, id, seq)
		}
	}
	delete(t.tables, key)
	delete(t.blocked, key)
	t.w.hdr.SchemaCookie++
	return nil
}

func (db *DB) DropIndex(sql string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.DropIndex(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) DropIndex(sql string) error {
	name, ifExists, err := parseDropObject(sql, "INDEX")
	if err != nil {
		return err
	}
	var found *Index
	for _, idx := range t.indexesAll {
		if foldName(idx.Name) == foldName(name) {
			found = idx
			break
		}
	}
	if found == nil {
		if ifExists {
			return nil
		}
		return fmt.Errorf("no such index: %s", name)
	}
	if strings.HasPrefix(strings.ToLower(found.Name), "sqlite_autoindex_") {
		return fmt.Errorf("%w: automatic index %s", ErrUnsupported, name)
	}
	if err := t.w.freeIndexTree(found.RootPage); err != nil {
		return err
	}
	_ = t.dropSchemaEntry(found.Name, "index")
	key := foldName(found.Table)
	list := t.indexesByTable[key]
	for i, idx := range list {
		if idx == found {
			t.indexesByTable[key] = append(list[:i], list[i+1:]...)
			break
		}
	}
	for i, idx := range t.indexesAll {
		if idx == found {
			t.indexesAll = append(t.indexesAll[:i], t.indexesAll[i+1:]...)
			break
		}
	}
	t.w.hdr.SchemaCookie++
	return nil
}

func (w *writeTx) freeIndexTree(root uint32) error {
	var tree, overflow []uint32
	if err := w.collectIndexPages(root, &tree, &overflow); err != nil {
		return err
	}
	for _, pgno := range overflow {
		if err := w.freePage(pgno); err != nil {
			return err
		}
	}
	for _, pgno := range tree {
		if err := w.freePage(pgno); err != nil {
			return err
		}
	}
	return nil
}

func (w *writeTx) freeTableTree(root uint32) error {
	var tree, overflow []uint32
	if err := w.collectTablePages(root, &tree, &overflow); err != nil {
		return err
	}
	for _, pgno := range overflow {
		if err := w.freePage(pgno); err != nil {
			return err
		}
	}
	for _, pgno := range tree {
		if err := w.freePage(pgno); err != nil {
			return err
		}
	}
	return nil
}

func (w *writeTx) collectTablePages(pgno uint32, tree, overflow *[]uint32) error {
	*tree = append(*tree, pgno)
	p, err := w.loadPage(pgno)
	if err != nil {
		return err
	}
	if p.typ == pageInteriorTable {
		for _, c := range p.cells {
			if err := w.collectTablePages(c.left, tree, overflow); err != nil {
				return err
			}
		}
		if p.right != 0 {
			return w.collectTablePages(p.right, tree, overflow)
		}
		return nil
	}
	for _, c := range p.cells {
		first := tableOverflowPointer(w.db, c.raw)
		for first != 0 {
			*overflow = append(*overflow, first)
			page, err := w.page(first)
			if err != nil {
				return err
			}
			first = binary.BigEndian.Uint32(page[0:4])
		}
	}
	return nil
}

func tableOverflowPointer(db *DB, raw []byte) uint32 {
	plen, n1, ok := decodeVarint(raw)
	if !ok {
		return 0
	}
	_, n2, ok := decodeVarint(raw[n1:])
	if !ok {
		return 0
	}
	local := db.localPayloadSize(int(plen), true)
	if local >= int(plen) {
		return 0
	}
	need := n1 + n2 + local + 4
	if need > len(raw) {
		return 0
	}
	return binary.BigEndian.Uint32(raw[need-4:])
}

func isDropTable(sql string) bool {
	i := skipSpace(sql, 0)
	return hasWordAt(sql, i, "DROP") && hasWordAt(sql, skipSpace(sql, i+4), "TABLE")
}

func isDropIndex(sql string) bool {
	i := skipSpace(sql, 0)
	return hasWordAt(sql, i, "DROP") && hasWordAt(sql, skipSpace(sql, i+4), "INDEX")
}

func isDropTrigger(sql string) bool {
	i := skipSpace(sql, 0)
	return hasWordAt(sql, i, "DROP") && hasWordAt(sql, skipSpace(sql, i+4), "TRIGGER")
}

func (db *DB) DropTrigger(sql string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.DropTrigger(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) DropTrigger(sql string) error {
	name, ifExists, err := parseDropObject(sql, "TRIGGER")
	if err != nil {
		return err
	}
	var found *Trigger
	for _, tr := range t.triggersAll {
		if foldName(tr.Name) == foldName(name) {
			found = tr
			break
		}
	}
	if found == nil {
		if ifExists {
			return nil
		}
		return fmt.Errorf("%w: trigger %s", ErrNoTable, name)
	}
	_ = t.dropSchemaEntry(found.Name, "trigger")
	key := foldName(found.Table)
	list := t.triggersByTable[key]
	for i, tr := range list {
		if tr == found {
			t.triggersByTable[key] = append(list[:i], list[i+1:]...)
			break
		}
	}
	for i, tr := range t.triggersAll {
		if tr == found {
			t.triggersAll = append(t.triggersAll[:i], t.triggersAll[i+1:]...)
			break
		}
	}
	t.w.hdr.SchemaCookie++
	return nil
}
