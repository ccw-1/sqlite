package sqlite

import (
	"fmt"
	"strconv"
	"strings"
)

// Index is one secondary index row from sqlite_schema.
type Index struct {
	Entry
	Table      string
	Columns    []string
	Exprs      []string
	Desc       []bool
	Collations []string
	WhereText  string
	Unique     bool
	HasExpr    bool
	Partial    bool
	// Supported reports whether this engine can maintain the index on inserts,
	// updates and deletes. A plain BINARY ASC index over ordinary columns of a
	// rowid table is supported, with or without UNIQUE.
	Supported bool
	cols      []int
	exprs     []qexpr
	where     qexpr
	keyLen    int
	// resolved marks an index whose column positions and expressions were
	// filled once, so a cached schema can share it across statements.
	resolved bool
	// IfNotExists makes CREATE INDEX accept an existing name.
	IfNotExists bool
}

// Indexes returns the secondary indexes in schema order. A SQLite automatic
// index (UNIQUE or PRIMARY KEY) has no SQL text and is returned with
// Supported=false.
func (db *DB) Indexes() ([]*Index, error) {
	lease1, err := db.readLock()
	if err != nil {
		return nil, err
	}
	defer db.readUnlock(lease1)
	return db.indexes()
}

func (db *DB) indexes() ([]*Index, error) {
	if out, ok := db.cachedIndexes(); ok {
		return out, nil
	}
	entries, err := db.entries()
	if err != nil {
		return nil, err
	}
	tableSets := make(map[string][][]string)
	for _, e := range entries {
		if e.Type != "table" || e.SQL == "" {
			continue
		}
		cols, cons, _, _, err := ParseCreateTableFull(e.SQL)
		if err != nil {
			continue
		}
		var sets [][]string
		for _, c := range cons {
			if c.Kind == "PRIMARY" && len(c.Columns) > 0 {
				sets = append(sets, append([]string(nil), c.Columns...))
			}
		}
		for _, c := range cols {
			if c.PK && !c.IsRowidAlias() {
				sets = append(sets, []string{c.Name})
			}
		}
		for _, c := range cols {
			if c.Unique {
				sets = append(sets, []string{c.Name})
			}
		}
		for _, c := range cons {
			if c.Kind == "UNIQUE" && len(c.Columns) > 0 {
				sets = append(sets, append([]string(nil), c.Columns...))
			}
		}
		tableSets[foldName(e.TblName)] = sets
	}
	var out []*Index
	for _, e := range entries {
		if e.Type != "index" {
			continue
		}
		idx := &Index{Entry: e, Table: e.TblName, Supported: false}
		if e.SQL == "" && strings.HasPrefix(strings.ToLower(e.Name), "sqlite_autoindex_") {
			n := autoIndexNumber(e.Name)
			sets := tableSets[foldName(e.TblName)]
			if n > 0 && n <= len(sets) {
				idx.Columns = append([]string(nil), sets[n-1]...)
				idx.Exprs = append([]string(nil), sets[n-1]...)
				idx.Unique = true
				idx.Supported = true
			}
		} else if e.SQL != "" {
			if p, err := parseCreateIndex(e.SQL); err == nil {
				idx.Table = p.Table
				idx.Columns = p.Columns
				idx.Exprs = p.Exprs
				idx.Desc = p.Desc
				idx.Collations = p.Collations
				idx.WhereText = p.WhereText
				idx.Partial = p.Partial
				idx.Unique = p.Unique
				idx.Supported = true
			}
		}
		out = append(out, idx)
	}
	// Resolve every index once against its table, so the cached schema can be
	// shared by later statements instead of cloned and resolved again.
	if tabs, err := db.tables(); err == nil {
		byName := make(map[string]*Table, len(tabs))
		for _, t := range tabs {
			byName[foldName(t.Name)] = t
		}
		for _, idx := range out {
			if t := byName[foldName(idx.Table)]; t != nil {
				if err := idx.resolve(t); err != nil {
					idx.Supported = false
				}
			}
		}
	}
	db.storeIndexes(out)
	return out, nil
}

func autoIndexNumber(name string) int {
	i := strings.LastIndexByte(name, '_')
	if i < 0 || i+1 >= len(name) {
		return 0
	}
	n, err := strconv.Atoi(name[i+1:])
	if err != nil {
		return 0
	}
	return n
}

func parseCreateIndex(sql string) (*Index, error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "CREATE") {
		return nil, fmt.Errorf("%w: expected CREATE", ErrSyntax)
	}
	i = skipSpace(sql, i+6)
	unique := false
	if hasWordAt(sql, i, "UNIQUE") {
		unique = true
		i = skipSpace(sql, i+6)
	}
	if !hasWordAt(sql, i, "INDEX") {
		return nil, fmt.Errorf("%w: expected INDEX", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	ifNotExists := false
	if hasWordAt(sql, i, "IF") {
		i = skipSpace(sql, i+2)
		if !hasWordAt(sql, i, "NOT") || !hasWordAt(sql, skipSpace(sql, i+3), "EXISTS") {
			return nil, fmt.Errorf("%w: expected IF NOT EXISTS", ErrSyntax)
		}
		ifNotExists = true
		i = skipSpace(sql, i+3)
		i = skipSpace(sql, i+6)
	}
	name, i, err := scanName(sql, i)
	if err != nil {
		return nil, err
	}
	i = skipSpace(sql, i)
	if !hasWordAt(sql, i, "ON") {
		return nil, fmt.Errorf("%w: expected ON", ErrSyntax)
	}
	i = skipSpace(sql, i+2)
	table, i, err := scanName(sql, i)
	if err != nil {
		return nil, err
	}
	i = skipSpace(sql, i)
	if i >= len(sql) || sql[i] != '(' {
		return nil, fmt.Errorf("%w: expected (", ErrSyntax)
	}
	end, ok := matchingParen(sql, i)
	if !ok {
		return nil, fmt.Errorf("%w: unterminated index column list", ErrSyntax)
	}
	body := sql[i+1 : end]
	items := splitTopLevel(body)
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: empty index column list", ErrSyntax)
	}
	idx := &Index{Entry: Entry{Type: "index", Name: name, TblName: table, SQL: sql}, Table: table, Unique: unique, IfNotExists: ifNotExists}
	for _, item := range items {
		exprText, coll, desc, err := parseIndexItem(item)
		if err != nil {
			return nil, err
		}
		idx.Columns = append(idx.Columns, "")
		idx.Exprs = append(idx.Exprs, exprText)
		idx.Desc = append(idx.Desc, desc)
		idx.Collations = append(idx.Collations, coll)
	}
	i = skipSpace(sql, end+1)
	if hasWordAt(sql, i, "WHERE") {
		idx.Partial = true
		idx.WhereText = strings.TrimSpace(sql[skipSpace(sql, i+5):])
	} else if i < len(sql) && sql[i] != ';' {
		return nil, fmt.Errorf("%w: trailing tokens in CREATE INDEX", ErrUnsupported)
	}
	return idx, nil
}

func parseIndexItem(item string) (exprText, coll string, desc bool, err error) {
	exprText = strings.TrimSpace(item)
	for {
		if hasSuffixWord(exprText, "DESC") {
			desc = true
			exprText = strings.TrimSpace(exprText[:len(exprText)-4])
			continue
		}
		if hasSuffixWord(exprText, "ASC") {
			exprText = strings.TrimSpace(exprText[:len(exprText)-3])
			continue
		}
		break
	}
	if pos := findTopLevelKeyword(exprText, "COLLATE"); pos >= 0 {
		coll = strings.TrimSpace(exprText[pos+7:])
		exprText = strings.TrimSpace(exprText[:pos])
		switch strings.ToUpper(coll) {
		case "BINARY":
			coll = "BINARY"
		case "NOCASE":
			coll = "NOCASE"
		case "DECIMAL":
			coll = "DECIMAL"
		case "UINT":
			coll = "UINT"
		default:
			if lookupUserCollation(coll) == nil {
				return "", "", false, fmt.Errorf("%w: index collation %s", ErrUnsupported, coll)
			}
		}
	}
	if exprText == "" {
		return "", "", false, fmt.Errorf("%w: empty index expression", ErrSyntax)
	}
	return exprText, coll, desc, nil
}

func (idx *Index) resolve(tab *Table) error {
	if idx.resolved {
		return nil
	}
	idx.cols = idx.cols[:0]
	idx.exprs = idx.exprs[:0]
	idx.HasExpr = false
	for len(idx.Collations) < len(idx.Exprs) {
		idx.Collations = append(idx.Collations, "")
	}
	for i, text := range idx.Exprs {
		e, err := parseExprText(text)
		if err != nil {
			return err
		}
		if exprHasAggregate(e) {
			return fmt.Errorf("%w: aggregate in index expression", ErrUnsupported)
		}
		if err := resolveExpr(e, tab); err != nil {
			return err
		}
		if c, ok := e.(*qcol); ok {
			idx.Columns[i] = c.name
			idx.cols = append(idx.cols, c.idx)
			if idx.Collations[i] == "" && c.idx >= 0 && c.idx < len(tab.Columns) {
				idx.Collations[i] = tab.Columns[c.idx].Collate
			}
		} else {
			idx.HasExpr = true
			idx.cols = append(idx.cols, -1)
		}
		idx.exprs = append(idx.exprs, e)
	}
	if idx.WhereText != "" {
		e, err := parseExprText(idx.WhereText)
		if err != nil {
			return err
		}
		if exprHasAggregate(e) {
			return fmt.Errorf("%w: aggregate in partial index predicate", ErrUnsupported)
		}
		if err := resolveExpr(e, tab); err != nil {
			return err
		}
		idx.where = e
	}
	idx.resolved = true
	return nil
}

func (idx *Index) keyValues(tab *Table, rowid int64, vals []Value) []Value {
	return idx.keyValuesInto(nil, tab, rowid, vals)
}

// keyValuesInto is keyValues appending to a caller-provided buffer, so a hot
// path can reuse scratch space instead of allocating a slice per row.
func (idx *Index) keyValuesInto(dst []Value, tab *Table, rowid int64, vals []Value) []Value {
	out := dst[:0]
	for _, e := range idx.exprs {
		v, err := e.eval(rowid, vals)
		if err != nil {
			v = Null()
		}
		out = append(out, v)
	}
	if tab.WithoutRowid {
		out = append(out, withoutRowidKey(tab, vals)...)
	} else {
		out = append(out, Int(rowid))
	}
	return out
}

func (idx *Index) matches(tab *Table, rowid int64, vals []Value) (bool, error) {
	if idx.where == nil {
		return true, nil
	}
	v, err := idx.where.eval(rowid, vals)
	if err != nil {
		return false, err
	}
	return truth(v), nil
}

func (db *DB) CreateIndex(sql string) (*Index, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	idx, err := tx.CreateIndex(sql)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return idx, nil
}

// CreateIndex executes CREATE INDEX for a plain, non-unique BINARY index over
// ordinary columns of a rowid table.
func (t *Tx) CreateIndex(sql string) (*Index, error) {
	if t.done {
		return nil, ErrDone
	}
	idx, err := parseCreateIndex(sql)
	if err != nil {
		return nil, err
	}
	tab, ok := t.tables[foldName(idx.Table)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoTable, idx.Table)
	}
	if err := idx.resolve(tab); err != nil {
		return nil, err
	}
	for _, other := range t.indexesAll {
		if foldName(other.Name) == foldName(idx.Name) {
			if idx.IfNotExists {
				return other, nil
			}
			return nil, fmt.Errorf("%w: index %s already exists", ErrConstraint, idx.Name)
		}
	}
	root := t.w.allocLeafIndex()
	rowid, err := t.w.maxRowid(1)
	if err != nil {
		return nil, err
	}
	rowid++
	rec := encodeRecord([]Value{
		{Kind: KindText, Bytes: []byte("index")},
		{Kind: KindText, Bytes: []byte(idx.Name)},
		{Kind: KindText, Bytes: []byte(idx.Table)},
		{Kind: KindInt, Int: int64(root)},
		{Kind: KindText, Bytes: []byte(sql)},
	})
	cell, err := t.w.buildLeafCell(rowid, rec)
	if err != nil {
		return nil, err
	}
	if err := t.w.insertTable(1, rowid, cell); err != nil {
		return nil, err
	}
	t.w.hdr.SchemaCookie++
	idx.RootPage = root
	idx.Supported = true
	t.indexesAll = append(t.indexesAll, idx)
	t.indexesByTable[foldName(tab.Name)] = append(t.indexesByTable[foldName(tab.Name)], idx)
	if err := t.w.rebuildIndex(idx, tab); err != nil {
		return nil, err
	}
	return idx, nil
}
