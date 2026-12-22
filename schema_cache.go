package sqlite

// Schema cache. Every table lookup used to walk the schema b-tree and decode
// its rows, which showed up as pread time on each query. The parsed schema is
// kept for the current schema cookie and file page count, and callers receive
// copies so a write transaction can mutate its own schema.

func cloneEntries(in []Entry) []Entry {
	if in == nil {
		return nil
	}
	return append([]Entry(nil), in...)
}

func cloneForeignKey(fk *ForeignKey) *ForeignKey {
	if fk == nil {
		return nil
	}
	c := *fk
	c.Columns = append([]string(nil), fk.Columns...)
	c.ChildColumns = append([]string(nil), fk.ChildColumns...)
	return &c
}

func cloneTable(t *Table) *Table {
	if t == nil {
		return nil
	}
	c := *t
	if t.Columns != nil {
		c.Columns = make([]Column, len(t.Columns))
		for i, col := range t.Columns {
			c.Columns[i] = col
			c.Columns[i].References = cloneForeignKey(col.References)
		}
	}
	c.PKOrder = append([]string(nil), t.PKOrder...)
	c.Checks = append([]string(nil), t.Checks...)
	// The parsed expressions are immutable once built, so clones share them.
	c.checkExprs = t.checkExprs
	c.genExprs = t.genExprs
	if t.UniqueSets != nil {
		c.UniqueSets = make([][]string, len(t.UniqueSets))
		for i, set := range t.UniqueSets {
			c.UniqueSets[i] = append([]string(nil), set...)
		}
	}
	if t.ForeignKeys != nil {
		c.ForeignKeys = make([]ForeignKey, len(t.ForeignKeys))
		for i, fk := range t.ForeignKeys {
			c.ForeignKeys[i] = fk
			c.ForeignKeys[i].Columns = append([]string(nil), fk.Columns...)
			c.ForeignKeys[i].ChildColumns = append([]string(nil), fk.ChildColumns...)
		}
	}
	return &c
}

func cloneTables(in []*Table) []*Table {
	if in == nil {
		return nil
	}
	out := make([]*Table, len(in))
	for i, t := range in {
		out[i] = cloneTable(t)
	}
	return out
}

func cloneIndexes(in []*Index) []*Index {
	if in == nil {
		return nil
	}
	out := make([]*Index, len(in))
	for i, idx := range in {
		c := *idx
		c.Columns = append([]string(nil), idx.Columns...)
		c.Exprs = append([]string(nil), idx.Exprs...)
		c.Desc = append([]bool(nil), idx.Desc...)
		c.Collations = append([]string(nil), idx.Collations...)
		c.cols = append([]int(nil), idx.cols...)
		out[i] = &c
	}
	return out
}

// schemaCacheValid reports whether the cached schema matches the header.
func (db *DB) schemaCacheValid() bool {
	return db.schemaValid && db.schemaCookie == db.hdr.SchemaCookie && db.schemaPages == db.filePages
}

func (db *DB) cachedEntries() ([]Entry, bool) {
	db.schemaMu.Lock()
	defer db.schemaMu.Unlock()
	if !db.schemaCacheValid() || db.schemaEntries == nil {
		return nil, false
	}
	return cloneEntries(db.schemaEntries), true
}

func (db *DB) cachedTables() ([]*Table, bool) {
	db.schemaMu.Lock()
	defer db.schemaMu.Unlock()
	if !db.schemaCacheValid() || !db.tablesValid || db.schemaTables == nil {
		return nil, false
	}
	// The tables are immutable once loaded, so the slice header is copied but the
	// tables are shared: a statement no longer clones the catalog. The header is
	// copied rather than returned, because DB.Tables hands this slice to callers who
	// may append to it.
	return append([]*Table(nil), db.schemaTables...), true
}

func (db *DB) cachedIndexes() ([]*Index, bool) {
	db.schemaMu.Lock()
	defer db.schemaMu.Unlock()
	if !db.schemaCacheValid() || !db.indexesValid || db.schemaIndexes == nil {
		return nil, false
	}
	// The indexes are immutable once loaded, so only the slice header is copied, for
	// the same reason as the tables.
	return append([]*Index(nil), db.schemaIndexes...), true
}

func (db *DB) storeEntries(entries []Entry) {
	db.schemaMu.Lock()
	defer db.schemaMu.Unlock()
	db.schemaEntries = cloneEntries(entries)
	db.schemaCookie = db.hdr.SchemaCookie
	db.schemaPages = db.filePages
	db.schemaValid = true
	db.schemaTables = nil
	db.schemaIndexes = nil
	db.tablesValid = false
	db.indexesValid = false
}

func (db *DB) storeTables(tables []*Table) {
	db.schemaMu.Lock()
	defer db.schemaMu.Unlock()
	db.schemaTables = append([]*Table(nil), tables...)
	db.tablesValid = true
}

func (db *DB) storeIndexes(indexes []*Index) {
	db.schemaMu.Lock()
	defer db.schemaMu.Unlock()
	db.schemaIndexes = append([]*Index(nil), indexes...)
	db.indexesValid = true
}

// invalidateSchema drops the cache after a write transaction.
func (db *DB) invalidateSchema() {
	db.schemaMu.Lock()
	db.schemaValid = false
	db.tablesValid = false
	db.indexesValid = false
	db.schemaMu.Unlock()
}
