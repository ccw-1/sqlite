package sqlite

import (
	"fmt"
	"strings"
)

func parseCreateVirtualSQL(sql string) (name, module, args string, ok bool) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "CREATE") {
		return
	}
	i = skipSpace(sql, i+len("CREATE"))
	if hasWordAt(sql, i, "VIRTUAL") {
		i = skipSpace(sql, i+len("VIRTUAL"))
	} else {
		return
	}
	if !hasWordAt(sql, i, "TABLE") {
		return
	}
	i = skipSpace(sql, i+len("TABLE"))
	if hasWordAt(sql, i, "IF") {
		i = skipSpace(sql, i+2)
		if !hasWordAt(sql, i, "NOT") {
			return
		}
		i = skipSpace(sql, i+len("NOT"))
		if !hasWordAt(sql, i, "EXISTS") {
			return
		}
		i = skipSpace(sql, i+len("EXISTS"))
	}
	name, i, err := scanName(sql, i)
	if err != nil {
		return "", "", "", false
	}
	i = skipSpace(sql, i)
	if !hasWordAt(sql, i, "USING") {
		return "", "", "", false
	}
	i = skipSpace(sql, i+len("USING"))
	module, i, err = scanName(sql, i)
	if err != nil {
		return "", "", "", false
	}
	i = skipSpace(sql, i)
	if i < len(sql) && sql[i] == '(' {
		end, ok := matchingParen(sql, i)
		if !ok {
			return "", "", "", false
		}
		args = strings.TrimSpace(sql[i+1 : end])
	}
	return name, strings.ToLower(module), args, true
}

func virtualTableRelation(db *DB, tab *Table, q *selectQuery) ([]string, [][]Value, error) {
	switch tab.Module {
	case "generate_series":
		var args []qexpr
		if tab.ModuleArgs != "" {
			for _, part := range splitTopLevel(tab.ModuleArgs) {
				e, err := parseExprText(part)
				if err != nil {
					return nil, nil, err
				}
				args = append(args, e)
			}
		}
		return generateSeriesRelation(args)
	case "json_each", "json_tree":
		var args []qexpr
		if tab.ModuleArgs != "" {
			for _, part := range splitTopLevel(tab.ModuleArgs) {
				e, err := parseExprText(part)
				if err != nil {
					return nil, nil, err
				}
				args = append(args, e)
			}
		}
		return jsonEachRelation(tab.Module, args)
	case "zipfile":
		return zipFileRelation(tab.ModuleArgs)
	case "rtree", "rtree_i32":
		return db.rtreeRelation(tab, q)
	case "fts3", "fts4", "fts5":
		pattern, havePattern := ftsMatchPatternForQuery(q, tab)
		if !db.ownsFTSTable(tab) && ftsOptionsFor(tab).contentless() {
			// The documents exist only in the index: the relation carries their
			// token lists so MATCH answers words, phrases and column filters.
			return db.ftsContentlessIndexRelation(tab)
		}
		var filter map[int64]bool
		if havePattern && !ftsQueryUsesAux(q) {
			var docs map[int64]bool
			var found bool
			var err error
			docs, found, err = db.ftsIndexDocids(tab, pattern)
			if err != nil {
				return nil, nil, err
			}
			if found {
				filter = docs
			}
		}
		return db.ftsRelation(tab, filter)
	case "fts4aux":
		return db.fts4auxRelation(tab)
	case "fts5vocab":
		return db.fts5VocabRelation(tab)
	case "fts3tokenize":
		return fts3tokenizeRelation(tab, q)
	case "dbstat":
		names, rows, err := db.dbstatRelation()
		if err != nil {
			return nil, nil, err
		}
		for i := range rows {
			rows[i] = append(rows[i], rows[i][2])
		}
		return names, rows, nil
	case "sqlite_dbpage":
		if tab.ModuleArgs != "" && !strings.EqualFold(strings.TrimSpace(tab.ModuleArgs), "schema=main") {
			return nil, nil, fmt.Errorf("%w: sqlite_dbpage arguments", ErrUnsupported)
		}
		names, rows, err := db.dbpageRelation()
		if err != nil {
			return nil, nil, err
		}
		for i := range rows {
			rows[i] = append(rows[i], rows[i][0])
		}
		return names, rows, nil
	}
	return nil, nil, fmt.Errorf("%w: %s", ErrNoModule, tab.Module)
}

func (db *DB) CreateVirtualTable(sql string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.createVirtualTable(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) createVirtualTable(sql string) error {
	name, module, args, ok := parseCreateVirtualSQL(sql)
	if !ok {
		return fmt.Errorf("%w: CREATE VIRTUAL TABLE", ErrSyntax)
	}
	if module != "generate_series" && module != "json_each" && module != "json_tree" && module != "sqlite_dbpage" && module != "dbstat" && module != "zipfile" && module != "rtree" && module != "rtree_i32" && module != "fts4aux" && module != "fts3tokenize" && module != "fts5vocab" && !isBasicFTSModule(module) {
		return fmt.Errorf("%w: %s", ErrNoModule, module)
	}
	key := foldName(name)
	if t.tables[key] != nil {
		if hasWordAt(sql, skipSpace(sql, len("CREATE VIRTUAL TABLE")), "IF") {
			return nil
		}
		return fmt.Errorf("%w: table %s already exists", ErrConstraint, name)
	}
	if module == "zipfile" {
		if _, _, err := zipFileRelation(args); err != nil {
			return err
		}
	}
	var cols []Column
	switch module {
	case "fts4aux":
		name, err := fts4auxTargetName(args)
		if err != nil {
			return err
		}
		target := t.tables[foldName(name)]
		if target == nil || !target.Virtual || (target.Module != "fts3" && target.Module != "fts4") {
			return fmt.Errorf("%w: fts4aux needs an fts3 or fts4 table", ErrNoTable)
		}
		cols = []Column{{Name: "term", Type: "TEXT"}, {Name: "col"}, {Name: "documents", Type: "INTEGER"}, {Name: "occurrences", Type: "INTEGER"}}
	case "fts5vocab":
		target, mode, err := fts5VocabSpec(args)
		if err != nil {
			return err
		}
		if t.tables[foldName(target)] == nil {
			return fmt.Errorf("%w: %s", ErrNoTable, target)
		}
		cols = fts5VocabColumns(mode)
	case "fts3tokenize":
		spec, err := fts3tokenizeSpec(args)
		if err != nil {
			return err
		}
		if _, err := tokenizerFromSpec(spec); err != nil {
			return err
		}
		cols = []Column{{Name: "input", Type: "TEXT"}, {Name: "token", Type: "TEXT"}, {Name: "start", Type: "INTEGER"}, {Name: "end", Type: "INTEGER"}, {Name: "position", Type: "INTEGER"}}
	}
	if module == "rtree" || module == "rtree_i32" {
		var err error
		cols, err = rtreeColumnDefs(args)
		if err != nil {
			return err
		}
		nodeSize := rtreeNodeSize(t.db.pageSize, (len(cols)-1)/2)
		for _, sql := range rtreeShadowCreateSQL(name, nodeSize) {
			if hasWordAt(sql, 0, "INSERT") {
				if _, err := t.insertRow(rtreeNodeShadowName(name), 1, []Value{Null(), Blob(make([]byte, nodeSize))}, true, true); err != nil {
					return err
				}
				continue
			}
			if _, err := t.createTable(sql); err != nil {
				return err
			}
		}
	} else if module == "fts3" || module == "fts4" {
		// The C library's fts3 and fts4 modules use their own shadow tables (%_segdir,
		// %_segments, %_stat) and its fts4 code refuses a file whose shadow tables are the
		// fts5 ones, with "SQL logic error" the moment it opens the schema. Writing such a
		// table here would produce a file the C library cannot open at all, so creation is
		// refused instead. fts5 is the module for a file the C library must read.
		return fmt.Errorf("%w: fts3 and fts4 tables cannot be created: their shadow tables are not the C library's and a file containing one would not open there. Use fts5", ErrUnsupported)
	} else if isBasicFTSModule(module) {
		if err := ftsValidateTokenizer(module, args); err != nil {
			return err
		}
		var err error
		cols, err = ftsColumnDefs(args)
		if err != nil {
			return err
		}
		// contentless_delete=1 needs a contentless table and a size row per document.
		if o := ftsOptionsFor(&Table{Module: module, ModuleArgs: args}); o.contentlessDelete {
			if !o.contentless() {
				return fmt.Errorf("%w: contentless_delete=1 requires a contentless table", ErrUnsupported)
			}
			if o.columnsize == 0 {
				return fmt.Errorf("%w: contentless_delete=1 is incompatible with columnsize=0", ErrUnsupported)
			}
		}
		// The shadow tables use the C library's names and shapes, so a file
		// this engine writes is a file the C library reads.
		for _, sql := range ftsCreateSQL(name, cols, ftsOptionsFor(&Table{Module: module, ModuleArgs: args})) {
			if _, err := t.createTable(sql); err != nil {
				return err
			}
		}
		for _, sh := range ftsShadowTables(name) {
			if p := t.tables[foldName(sh)]; p != nil {
				p.Shadow = true
			}
		}
		// The version row is what the C library requires; the marker records
		// that this engine maintains the index (the C library ignores it).
		if _, err := t.insert(ftsConfigName(name), 0, []Value{Text("version"), Int(4)}, false); err != nil {
			return err
		}
		if _, err := t.insert(ftsConfigName(name), 0, []Value{Text(ftsOwnerMarker), Int(1)}, false); err != nil {
			return err
		}
		if tab := t.tables[foldName(name)]; tab != nil {
			if err := t.ftsWriteEmptyIndex(tab, len(cols)); err != nil {
				return err
			}
		}
	}
	tab := &Table{Entry: Entry{Type: "table", Name: name, TblName: name, RootPage: 0, SQL: sql},
		RowidAlias: -1, Virtual: true, Module: module, ModuleArgs: args, ColumnsOK: true}
	if len(cols) > 0 {
		tab.Columns = cols
		tab.RowidAlias = 0
	}
	rec := encodeRecord([]Value{Text("table"), Text(name), Text(name), Int(0), Text(sql)})
	rowid, err := t.w.maxRowid(1)
	if err != nil {
		return err
	}
	rowid++
	cell, err := t.w.buildLeafCell(rowid, rec)
	if err != nil {
		return err
	}
	if err := t.w.insertTable(1, rowid, cell); err != nil {
		return err
	}
	t.tables[key] = tab
	t.w.hdr.SchemaCookie++
	return nil
}

func virtualRowidModule(module string) bool {
	if isBasicFTSModule(module) || module == "fts4aux" || module == "fts3tokenize" {
		return true
	}
	switch module {
	case "generate_series", "json_each", "json_tree", "dbstat", "sqlite_dbpage":
		return true
	}
	return false
}
