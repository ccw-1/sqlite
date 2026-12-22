package sqlite

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

func parsePragma(sql string) (name, arg, value string, hasArg, hasValue bool, err error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "PRAGMA") {
		return "", "", "", false, false, fmt.Errorf("%w: expected PRAGMA", ErrSyntax)
	}
	i = skipSpace(sql, i+6)
	name, i, err = scanName(sql, i)
	if err != nil {
		return "", "", "", false, false, err
	}
	i = skipSpace(sql, i)
	if i < len(sql) && sql[i] == '(' {
		body, next, e := scanParen(sql, i)
		if e != nil {
			return "", "", "", false, false, e
		}
		arg = strings.TrimSpace(body)
		hasArg = true
		i = skipSpace(sql, next)
	} else if i < len(sql) && sql[i] == '=' {
		i = skipSpace(sql, i+1)
		value = strings.TrimSpace(sql[i:])
		hasValue = true
		i = len(sql)
	}
	if hasValue && strings.HasSuffix(value, ";") {
		value = strings.TrimSpace(strings.TrimSuffix(value, ";"))
	}
	if i < len(sql) && sql[i] == ';' {
		i++
	}
	if i < len(sql) {
		return "", "", "", false, false, fmt.Errorf("%w: trailing PRAGMA text", ErrSyntax)
	}
	return name, arg, value, hasArg, hasValue, nil
}

func splitPragmaSchema(sql string) (schema, rest string, ok bool) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "PRAGMA") {
		return "", "", false
	}
	i = skipSpace(sql, i+len("PRAGMA"))
	first, next, err := scanName(sql, i)
	if err != nil {
		return "", "", false
	}
	j := skipSpace(sql, next)
	if j >= len(sql) || sql[j] != '.' {
		return "", "", false
	}
	k := skipSpace(sql, j+1)
	if k >= len(sql) {
		return "", "", false
	}
	return first, strings.TrimSpace(sql[k:]), true
}

func (db *DB) pragmaSchemaTarget(schema, rest string) (*DB, string, error) {
	switch strings.ToLower(schema) {
	case "main":
		if db.isTemp {
			return nil, "", fmt.Errorf("%w: no such database: main", ErrNoTable)
		}
		return db, rest, nil
	case "temp":
		if db.isTemp {
			return db, rest, nil
		}
		tmp, err := db.ensureTemp()
		if err != nil {
			return nil, "", err
		}
		return tmp, rest, nil
	}
	if ad := db.attached[foldName(schema)]; ad != nil {
		return ad, rest, nil
	}
	return nil, "", fmt.Errorf("%w: no such database: %s", ErrNoTable, schema)
}

func pragmaInt(s string) (int64, error) {
	return strconv.ParseInt(strings.TrimSpace(s), 10, 64)
}

func (db *DB) execPragma(sql string) (Result, error) {
	if schema, rest, ok := splitPragmaSchema(sql); ok {
		target, r, err := db.pragmaSchemaTarget(schema, rest)
		if err != nil {
			return Result{}, err
		}
		return target.execPragma("PRAGMA " + r)
	}
	name, _, value, _, hasValue, err := parsePragma(sql)
	if err != nil {
		return Result{}, err
	}
	if !hasValue {
		if strings.EqualFold(name, "optimize") {
			return Result{}, db.Optimize()
		}
		if strings.EqualFold(name, "shrink_memory") {
			db.cache.clear()
			db.stmtMu.Lock()
			db.stmtCache = nil
			db.stmtMu.Unlock()
		}
		return Result{}, nil
	}
	switch strings.ToLower(name) {
	case "wal_checkpoint":
		_, _, _, err := db.CheckpointInfo()
		return Result{}, err
	case "user_version":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		return Result{}, db.setHeaderField(func(h *Header) { h.UserVersion = uint32(n) })
	case "application_id":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		return Result{}, db.setHeaderField(func(h *Header) { h.ApplicationID = uint32(n) })
	case "recursive_triggers":
		db.recursiveTriggers = strings.EqualFold(value, "on") || value == "1"
		return Result{}, nil
	case "foreign_keys":
		v := strings.ToLower(strings.TrimSpace(value))
		switch v {
		case "on", "true":
			db.foreignKeys = 1
		case "off", "false":
			db.foreignKeys = 0
		default:
			n, err := pragmaInt(value)
			if err != nil {
				return Result{}, err
			}
			db.foreignKeys = int(n)
		}
		return Result{}, nil
	case "cache_size":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		db.applyCacheSize(n)
		return Result{}, nil
	case "synchronous":
		switch strings.ToUpper(strings.TrimSpace(value)) {
		case "OFF":
			db.synchronous = 0
		case "NORMAL":
			db.synchronous = 1
		case "FULL":
			db.synchronous = 2
		case "EXTRA":
			db.synchronous = 3
		default:
			n, err := pragmaInt(value)
			if err != nil {
				return Result{}, err
			}
			db.synchronous = int(n)
		}
		return Result{}, nil
	case "temp_store":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		db.tempStore = int(n)
		return Result{}, nil
	case "busy_timeout":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		db.busyTimeout = int(n)
		return Result{}, nil
	case "mmap_size":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		db.setMmapSize(n)
		return Result{}, nil
	case "page_size":
		// The C library applies a page size only to an empty database, and ignores a size
		// outside its range or a database that already has content, without an error.
		if n, err := pragmaInt(value); err == nil {
			db.applyPageSize(int(n))
		}
		return Result{}, nil
	case "journal_size_limit":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		db.journalSizeLimit = n
		return Result{}, nil
	case "locking_mode":
		return Result{}, db.setLockingMode(value)
	case "max_page_count":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		if n < int64(db.hdr.PageCount) {
			n = int64(db.hdr.PageCount)
		}
		if n > 0xFFFFFFFE {
			n = 0xFFFFFFFE
		}
		db.maxPageCount = uint32(n)
		return Result{}, nil
	case "journal_mode":
		_, err := db.setJournalMode(value)
		return Result{}, err
	case "query_only":
		n, ok := pragmaBoolValue(value)
		if !ok {
			var err error
			n, err = pragmaInt(value)
			if err != nil {
				return Result{}, err
			}
		}
		db.queryOnly = int(n)
		return Result{}, nil
	case "soft_heap_limit":
		n, err := pragmaInt(value)
		if err != nil || n < 0 {
			return Result{}, fmt.Errorf("%w: soft_heap_limit", ErrSyntax)
		}
		db.setPragmaDirect("soft_heap_limit", n)
		db.applyHeapLimits()
		return Result{}, nil
	case "hard_heap_limit":
		n, err := pragmaInt(value)
		if err != nil || n < 0 {
			return Result{}, fmt.Errorf("%w: hard_heap_limit", ErrSyntax)
		}
		db.setPragmaDirect("hard_heap_limit", n)
		db.applyHeapLimits()
		return Result{}, nil
	case "cell_size_check":
		n, ok := pragmaBoolValue(value)
		if !ok {
			var err error
			n, err = pragmaInt(value)
			if err != nil {
				return Result{}, err
			}
		}
		db.cellSizeCheck = int(n)
		db.setPragmaDirect("cell_size_check", n)
		return Result{}, nil
	case "auto_vacuum":
		v := strings.ToLower(strings.TrimSpace(value))
		switch v {
		case "none":
			db.autoVacuum = 0
		case "full":
			db.autoVacuum = 1
		case "incremental":
			db.autoVacuum = 2
		default:
			n, err := pragmaInt(value)
			if err != nil || n < 0 || n > 2 {
				return Result{}, fmt.Errorf("%w: auto_vacuum", ErrSyntax)
			}
			db.autoVacuum = int(n)
		}
		return Result{}, nil
	case "secure_delete":
		v := strings.ToLower(strings.TrimSpace(value))
		if v == "fast" {
			db.secureDelete = 2
			return Result{}, nil
		}
		n, ok := pragmaBoolValue(value)
		if !ok {
			var err error
			n, err = pragmaInt(value)
			if err != nil {
				return Result{}, err
			}
		}
		db.secureDelete = int(n)
		return Result{}, nil
	case "trusted_schema":
		n, ok := pragmaBoolValue(value)
		if !ok {
			var err error
			n, err = pragmaInt(value)
			if err != nil {
				return Result{}, err
			}
		}
		db.trustedSchema = int(n)
		return Result{}, nil
	case "writable_schema":
		if strings.EqualFold(strings.TrimSpace(value), "RESET") {
			db.writableSchema = 0
			return Result{}, nil
		}
		n, ok := pragmaBoolValue(value)
		if !ok {
			var err error
			n, err = pragmaInt(value)
			if err != nil {
				return Result{}, err
			}
		}
		db.writableSchema = int(n)
		return Result{}, nil
	case "wal_autocheckpoint":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		db.walAutoCheckpoint = int(n)
		return Result{}, nil
	case "temp_store_directory":
		dir := strings.Trim(strings.TrimSpace(value), "'\"")
		if dir != "" {
			st, err := os.Stat(dir)
			if err != nil || !st.IsDir() {
				return Result{}, fmt.Errorf("%w: not a writable directory", ErrSyntax)
			}
			f, err := os.CreateTemp(dir, ".sqlite-test-*")
			if err != nil {
				return Result{}, fmt.Errorf("%w: not a writable directory", ErrSyntax)
			}
			name := f.Name()
			f.Close()
			_ = os.Remove(name)
		}
		db.tempStoreDir = dir
		return Result{}, nil
	case "default_cache_size":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		db.applyCacheSize(n)
		if _, err := db.setPragmaIntValue(name, value); err != nil {
			return Result{}, err
		}
		return Result{}, nil
	}
	if ok, err := db.setPragmaIntValue(name, value); ok {
		return Result{}, err
	}
	return Result{}, fmt.Errorf("%w: PRAGMA %s", ErrUnsupported, name)
}

func (t *Tx) execPragma(sql string) (Result, error) {
	name, _, value, _, hasValue, err := parsePragma(sql)
	if err != nil {
		return Result{}, err
	}
	if !hasValue {
		if strings.EqualFold(name, "shrink_memory") {
			t.db.cache.clear()
			t.db.stmtMu.Lock()
			t.db.stmtCache = nil
			t.db.stmtMu.Unlock()
		}
		return Result{}, nil
	}
	switch strings.ToLower(name) {
	case "user_version":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		if _, err := t.w.mutate(1); err != nil {
			return Result{}, err
		}
		t.w.hdr.UserVersion = uint32(n)
		return Result{}, nil
	case "application_id":
		n, err := pragmaInt(value)
		if err != nil {
			return Result{}, err
		}
		if _, err := t.w.mutate(1); err != nil {
			return Result{}, err
		}
		t.w.hdr.ApplicationID = uint32(n)
		return Result{}, nil
	case "recursive_triggers":
		t.recursiveTriggers = strings.EqualFold(value, "on") || value == "1"
		t.db.recursiveTriggers = t.recursiveTriggers
		return Result{}, nil
	case "ignore_check_constraints":
		if _, err := t.db.setPragmaIntValue(name, value); err != nil {
			return Result{}, err
		}
		t.ignoreChecks = t.db.pragmaIntValue(name) != 0
		return Result{}, nil
	case "defer_foreign_keys":
		if _, err := t.db.setPragmaIntValue(name, value); err != nil {
			return Result{}, err
		}
		t.deferAllFK = t.db.pragmaIntValue(name) != 0
		return Result{}, nil
	case "foreign_keys", "cache_size", "synchronous", "temp_store", "busy_timeout", "mmap_size", "journal_size_limit", "locking_mode", "max_page_count", "query_only", "auto_vacuum", "secure_delete", "trusted_schema", "writable_schema", "wal_autocheckpoint", "temp_store_directory":
		return t.db.execPragma(sql)
	}
	return t.db.execPragma(sql)
}

func (db *DB) walCheckpointRows(sql string) (*Rows, error) {
	_, arg, _, hasArg, _, err := parsePragma(sql)
	if err != nil {
		return nil, err
	}
	if hasArg {
		switch strings.ToLower(strings.TrimSpace(arg)) {
		case "passive", "full", "restart", "truncate", "":
		default:
			return nil, fmt.Errorf("%w: wal_checkpoint mode %s", ErrSyntax, arg)
		}
	}
	busy, log, done, err := db.CheckpointInfo()
	if err != nil {
		return nil, err
	}
	return &Rows{
		cols: []string{"busy", "log", "checkpointed"},
		data: [][]Value{{Int(busy), Int(log), Int(done)}},
	}, nil
}

func (db *DB) setHeaderField(set func(*Header)) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.w.mutate(1); err != nil {
		tx.Rollback()
		return err
	}
	set(&tx.w.hdr)
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

func (db *DB) pragmaRows(sql string) (*Rows, error) {
	if schema, rest, ok := splitPragmaSchema(sql); ok {
		if strings.EqualFold(schema, "main") && hasWordAt(rest, 0, "table_list") {
			return db.pragmaTableList(false)
		}
		target, r, err := db.pragmaSchemaTarget(schema, rest)
		if err != nil {
			return nil, err
		}
		return target.pragmaRows("PRAGMA " + r)
	}
	name, arg, value, hasArg, hasValue, err := parsePragma(sql)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(name, "optimize") && !hasValue {
		if err := db.Optimize(); err != nil {
			return nil, err
		}
		return &Rows{cols: []string{"optimize"}}, nil
	}
	if strings.EqualFold(name, "journal_mode") && hasValue {
		mode, err := db.setJournalMode(value)
		if err != nil {
			return nil, err
		}
		return &Rows{cols: []string{"journal_mode"}, data: [][]Value{{Text(mode)}}}, nil
	}
	if hasValue {
		if _, err := db.execPragma(sql); err != nil {
			return nil, err
		}
		if pragmaSetterSilent(name) {
			return &Rows{}, nil
		}
	}
	one := func(col string, v Value) *Rows {
		return &Rows{cols: []string{col}, data: [][]Value{{v}}}
	}
	switch strings.ToLower(name) {
	case "wal_checkpoint":
		return db.walCheckpointRows(sql)
	case "user_version":
		return one("user_version", Int(int64(db.hdr.UserVersion))), nil
	case "application_id":
		return one("application_id", Int(int64(db.hdr.ApplicationID))), nil
	case "schema_version":
		return one("schema_version", Int(int64(db.hdr.SchemaCookie))), nil
	case "page_size":
		return one("page_size", Int(int64(db.hdr.PageSize))), nil
	case "page_count":
		return one("page_count", Int(int64(db.hdr.PageCount))), nil
	case "freelist_count":
		return one("freelist_count", Int(int64(db.hdr.FreelistPages))), nil
	case "encoding":
		return one("encoding", Text(db.hdr.Encoding.String())), nil
	case "max_page_count":
		return one("max_page_count", Int(int64(db.maxPageCount))), nil
	case "journal_mode":
		mode := db.journalMode
		if mode == "" {
			mode = db.hdr.JournalMode()
		}
		return one("journal_mode", Text(mode)), nil
	case "data_version":
		db.refreshDataVersion()
		return one("data_version", Int(db.dataVersion)), nil
	case "query_only":
		return one("query_only", Int(int64(db.queryOnly))), nil
	case "auto_vacuum":
		return one("auto_vacuum", Int(int64(db.autoVacuum))), nil
	case "secure_delete":
		return one("secure_delete", Int(int64(db.secureDelete))), nil
	case "trusted_schema":
		return one("trusted_schema", Int(int64(db.trustedSchema))), nil
	case "writable_schema":
		return one("writable_schema", Int(int64(db.writableSchema))), nil
	case "wal_autocheckpoint":
		return one("wal_autocheckpoint", Int(int64(db.walAutoCheckpoint))), nil
	case "function_list":
		return pragmaFunctionList(), nil
	case "module_list":
		return pragmaNameList([]string{"bytecode", "completion", "dbstat", "fsdir", "fts3", "fts3tokenize", "fts4", "fts4aux", "fts5", "fts5vocab", "generate_series", "json_each", "json_tree", "rtree", "rtree_i32", "sqlite_dbpage", "sqlite_stmt", "tables_used", "zipfile"}), nil
	case "compile_options":
		return pragmaCompileOptions(), nil
	case "pragma_list":
		return pragmaNameList(pragmaSupportedNames), nil
	case "collation_list":
		return pragmaCollationList(), nil
	case "recursive_triggers":
		if db.recursiveTriggers {
			return one("recursive_triggers", Int(1)), nil
		}
		return one("recursive_triggers", Int(0)), nil
	case "foreign_keys":
		return one("foreign_keys", Int(int64(db.foreignKeys))), nil
	case "cache_size":
		return one("cache_size", Int(db.cacheSize)), nil
	case "synchronous":
		return one("synchronous", Int(int64(db.synchronous))), nil
	case "temp_store":
		return one("temp_store", Int(int64(db.tempStore))), nil
	case "busy_timeout":
		return one("timeout", Int(int64(db.busyTimeout))), nil
	case "mmap_size":
		return one("mmap_size", Int(db.mmapSize)), nil
	case "journal_size_limit":
		return one("journal_size_limit", Int(db.journalSizeLimit)), nil
	case "locking_mode":
		return one("locking_mode", Text(db.lockingMode)), nil
	case "foreign_key_list":
		if !hasArg {
			return nil, fmt.Errorf("%w: foreign_key_list needs a table", ErrSyntax)
		}
		return db.pragmaForeignKeyList(arg)
	case "foreign_key_check":
		return db.pragmaForeignKeyCheck(arg)
	case "integrity_check":
		return db.pragmaIntegrity(name, true)
	case "quick_check":
		return db.pragmaIntegrity(name, false)
	case "database_list":
		var data [][]Value
		data = append(data, []Value{Int(0), Text("main"), Text(db.path)})
		seq := 1
		if db.temp != nil {
			data = append(data, []Value{Int(1), Text("temp"), Text("")})
			seq++
		}
		for _, name := range db.attachedOrder {
			if ad := db.attached[foldName(name)]; ad != nil {
				data = append(data, []Value{Int(int64(seq)), Text(name), Text(ad.path)})
				seq++
			}
		}
		return &Rows{cols: []string{"seq", "name", "file"}, data: data}, nil
	case "table_info", "table_xinfo":
		if !hasArg {
			return nil, fmt.Errorf("%w: table_info needs a table", ErrSyntax)
		}
		return db.pragmaTableInfo(arg, strings.EqualFold(name, "table_xinfo"))
	case "index_list":
		if !hasArg {
			return nil, fmt.Errorf("%w: index_list needs a table", ErrSyntax)
		}
		return db.pragmaIndexList(arg)
	case "index_info", "index_xinfo":
		if !hasArg {
			return nil, fmt.Errorf("%w: index_info needs an index", ErrSyntax)
		}
		return db.pragmaIndexInfo(arg, strings.EqualFold(name, "index_xinfo"))
	case "table_list":
		return db.pragmaTableList(true)
	case "optimize":
		return &Rows{cols: []string{"optimize"}}, nil
	case "incremental_vacuum":
		return &Rows{cols: []string{"incremental_vacuum"}}, nil
	case "shrink_memory":
		db.cache.clear()
		db.stmtMu.Lock()
		db.stmtCache = nil
		db.stmtMu.Unlock()
		return &Rows{}, nil
	case "temp_store_directory":
		if db.tempStoreDir == "" {
			return &Rows{cols: []string{"temp_store_directory"}}, nil
		}
		return one("temp_store_directory", Text(db.tempStoreDir)), nil
	}
	if _, ok := pragmaIntDefaults[strings.ToLower(name)]; ok {
		return one(name, Int(db.pragmaIntValue(name))), nil
	}
	return nil, fmt.Errorf("%w: PRAGMA %s", ErrUnsupported, name)
}

func (db *DB) pragmaTableInfo(name string, xinfo bool) (*Rows, error) {
	var tab *Table
	var err error
	if db.temp != nil {
		if t, e := db.temp.tableLookup(name); e == nil {
			tab = t
		} else if v := db.temp.viewLookup(name); v != nil {
			tab, err = db.temp.viewTable(v)
		}
	}
	if tab == nil {
		tab, err = db.tableLookup(name)
	}
	if tab == nil && err != nil {
		v := db.viewLookup(name)
		if v == nil {
			return nil, err
		}
		tab, err = db.viewTable(v)
		if err != nil {
			return nil, err
		}
	}
	var data [][]Value
	for i, c := range tab.Columns {
		// A generated column is left out of table_info and reported as hidden by
		// table_xinfo: 2 for a virtual column, 3 for a stored one.
		if c.Generated != "" && !xinfo {
			continue
		}
		notnull := 0
		if c.NotNull || tab.WithoutRowid && c.PK {
			// A WITHOUT ROWID primary key column is implicitly NOT NULL.
			notnull = 1
		}
		pk := 0
		if c.PK {
			pk = i + 1
		}
		def := Null()
		if c.Default != "" {
			def = Text(c.Default)
		}
		row := []Value{Int(int64(i)), Text(c.Name), Text(c.Type), Int(int64(notnull)), def, Int(int64(pk))}
		if xinfo {
			hidden := 0
			if c.Generated != "" {
				if c.Stored {
					hidden = 3
				} else {
					hidden = 2
				}
			}
			row = append(row, Int(int64(hidden)))
		}
		data = append(data, row)
	}
	cols := []string{"cid", "name", "type", "notnull", "dflt_value", "pk"}
	if xinfo {
		cols = append(cols, "hidden")
	}
	return &Rows{cols: cols, data: data}, nil
}

func (db *DB) pragmaIndexList(table string) (*Rows, error) {
	var indexes []*Index
	var err error
	if db.temp != nil {
		if _, e := db.temp.tableLookup(table); e == nil {
			indexes, err = db.temp.indexes()
		}
	}
	if indexes == nil {
		indexes, err = db.indexes()
	}
	if err != nil {
		return nil, err
	}
	cols := []string{"seq", "name", "unique", "origin", "partial"}
	var data [][]Value
	seq := 0
	// A WITHOUT ROWID table's primary key is an implicit index; the C library
	// lists it with origin "pk".
	if tab, e := db.tableLookup(table); e == nil && tab != nil && tab.WithoutRowid && tab.RootPage != 0 {
		data = append(data, []Value{Int(0), Text("sqlite_autoindex_" + tab.Name + "_1"), Int(1), Text("pk"), Int(0)})
		seq = 1
	}
	// Indexes are listed newest first, which is the order the C library uses.
	for i := len(indexes) - 1; i >= 0; i-- {
		idx := indexes[i]
		if foldName(idx.Table) != foldName(table) {
			continue
		}
		u := 0
		if idx.Unique {
			u = 1
		}
		p := 0
		if idx.Partial {
			p = 1
		}
		data = append(data, []Value{Int(int64(seq)), Text(idx.Name), Int(int64(u)), Text("c"), Int(int64(p))})
		seq++
	}
	return &Rows{cols: cols, data: data}, nil
}

func (db *DB) pragmaIndexInfo(name string, xinfo bool) (*Rows, error) {
	var indexes []*Index
	var err error
	fromTemp := false
	if db.temp != nil {
		indexes, _ = db.temp.indexes()
		if hasIndexName(indexes, name) {
			fromTemp = true
		} else {
			indexes = nil
		}
	}
	if indexes == nil {
		indexes, err = db.indexes()
	}
	if err != nil {
		return nil, err
	}
	var idx *Index
	for _, x := range indexes {
		if foldName(x.Name) == foldName(name) {
			idx = x
			break
		}
	}
	if idx == nil {
		// The primary key of a WITHOUT ROWID table is an implicit index named
		// sqlite_autoindex_<table>_1, whose columns are the primary key.
		if tab := db.withoutRowidPKTable(name); tab != nil {
			return db.indexInfoRows(tab.Name, tab.PKColumnsForIndex(), xinfo)
		}
		return nil, fmt.Errorf("no such index: %s", name)
	}
	var tab *Table
	if fromTemp {
		tab, err = db.temp.tableLookup(idx.Table)
	} else {
		tab, err = db.tableLookup(idx.Table)
	}
	if err != nil {
		return nil, err
	}
	if err := idx.resolve(tab); err != nil {
		return nil, err
	}
	cols := []string{"seqno", "cid", "name"}
	if xinfo {
		cols = append(cols, "desc", "coll", "key")
	}
	var data [][]Value
	for i := range idx.Exprs {
		cid := idx.cols[i]
		nv := Null()
		if cid >= 0 {
			nv = Text(idx.Columns[i])
		} else {
			cid = -2
		}
		row := []Value{Int(int64(i)), Int(int64(cid)), nv}
		if xinfo {
			d := 0
			if descAt(idx.Desc, i) {
				d = 1
			}
			coll := idx.Collations[i]
			if coll == "" {
				coll = "BINARY"
			}
			row = append(row, Int(int64(d)), Text(coll), Int(1))
		}
		data = append(data, row)
	}
	if xinfo && tab != nil && !tab.WithoutRowid {
		// Every index of a rowid table ends with the rowid as an auxiliary key,
		// which the C library reports as cid -1.
		data = append(data, []Value{Int(int64(len(data))), Int(-1), Null(), Int(0), Text("BINARY"), Int(0)})
	}
	return &Rows{cols: cols, data: data}, nil
}

// pragmaIntegrity answers integrity_check (rows and structure) and quick_check
// (structure only, as the C library does).
func (db *DB) pragmaIntegrity(col string, content bool) (*Rows, error) {
	tables, err := db.tables()
	if err != nil {
		return nil, err
	}
	var problems [][]Value
	indexes, err := db.indexes()
	if err != nil {
		return nil, err
	}
	for _, msg := range db.integrityProblems(tables, indexes) {
		problems = append(problems, []Value{Text(msg)})
	}
	for _, t := range tables {
		if !content {
			break
		}
		var scanErr error
		if t.WithoutRowid {
			scanErr = db.scanWithoutRowid(t, func(int64, []Value, int) error { return nil })
		} else {
			scanErr = db.scanTable(t, func(int64, []Value) error { return nil })
		}
		if scanErr != nil {
			problems = append(problems, []Value{Text(scanErr.Error())})
		}
	}
	if len(problems) == 0 {
		problems = append(problems, []Value{Text("ok")})
	}
	return &Rows{cols: []string{col}, data: problems}, nil
}

func (db *DB) pragmaForeignKeyList(name string) (*Rows, error) {
	tab, err := db.tableLookup(name)
	if err != nil {
		return nil, err
	}
	cols := []string{"id", "seq", "table", "from", "to", "on_update", "on_delete", "match"}
	var data [][]Value
	for id, fk := range tab.ForeignKeys {
		for seq, from := range fk.ChildColumns {
			to := Null()
			if seq < len(fk.Columns) {
				to = Text(fk.Columns[seq])
			}
			onUpdate := fk.OnUpdate
			if onUpdate == "" {
				onUpdate = "NO ACTION"
			}
			onDelete := fk.OnDelete
			if onDelete == "" {
				onDelete = "NO ACTION"
			}
			data = append(data, []Value{
				Int(int64(id)), Int(int64(seq)), Text(fk.Table), Text(from),
				to, Text(onUpdate), Text(onDelete), Text("NONE"),
			})
		}
	}
	return &Rows{cols: cols, data: data}, nil
}

func tableListCatalog(src *DB, schema string) ([][]Value, error) {
	tables, err := src.tables()
	if err != nil {
		return nil, err
	}
	views, err := src.views()
	if err != nil {
		return nil, err
	}
	var data [][]Value
	for _, t := range tables {
		wr := 0
		if t.WithoutRowid {
			wr = 1
		}
		st := 0
		if t.Strict {
			st = 1
		}
		data = append(data, []Value{Text(schema), Text(t.Name), Text("table"), Int(int64(len(t.Columns))), Int(int64(wr)), Int(int64(st))})
	}
	for _, v := range views {
		data = append(data, []Value{Text(schema), Text(v.Name), Text("view"), Int(int64(src.viewColumnCount(v.Name))), Int(0), Int(0)})
	}
	return data, nil
}

func tableListSchemaRow(schema, name string) []Value {
	return []Value{Text(schema), Text(name), Text("table"), Int(5), Int(0), Int(0)}
}

func (db *DB) pragmaTableList(includeTemp bool) (*Rows, error) {
	cols := []string{"schema", "name", "type", "ncol", "wr", "strict"}
	if db.isTemp {
		data, err := tableListCatalog(db, "temp")
		if err != nil {
			return nil, err
		}
		data = append(data, tableListSchemaRow("temp", "sqlite_temp_schema"))
		return &Rows{cols: cols, data: data}, nil
	}
	if db.attachedAlias != "" {
		data, err := tableListCatalog(db, db.attachedAlias)
		if err != nil {
			return nil, err
		}
		data = append(data, tableListSchemaRow(db.attachedAlias, "sqlite_schema"))
		return &Rows{cols: cols, data: data}, nil
	}
	var data [][]Value
	if includeTemp {
		for _, alias := range db.attachedOrder {
			ad := db.attached[foldName(alias)]
			if ad == nil {
				continue
			}
			rows, err := tableListCatalog(ad, alias)
			if err != nil {
				return nil, err
			}
			data = append(data, rows...)
			data = append(data, tableListSchemaRow(alias, "sqlite_schema"))
		}
	}
	rows, err := tableListCatalog(db, "main")
	if err != nil {
		return nil, err
	}
	data = append(data, rows...)
	data = append(data, tableListSchemaRow("main", "sqlite_schema"))
	if !includeTemp {
		return &Rows{cols: cols, data: data}, nil
	}
	if db.temp != nil {
		rows, err := tableListCatalog(db.temp, "temp")
		if err != nil {
			return nil, err
		}
		data = append(data, rows...)
	}
	data = append(data, tableListSchemaRow("temp", "sqlite_temp_schema"))
	return &Rows{cols: cols, data: data}, nil
}

func (db *DB) pragmaForeignKeyCheck(name string) (*Rows, error) {
	tables, err := db.tables()
	if err != nil {
		return nil, err
	}
	cols := []string{"table", "rowid", "parent", "fkid"}
	var data [][]Value
	for _, child := range tables {
		if name != "" && foldName(child.Name) != foldName(name) {
			continue
		}
		for fkid, fk := range child.ForeignKeys {
			parent := findTable(tables, fk.Table)
			if parent == nil {
				continue
			}
			parentCols := append([]string(nil), fk.Columns...)
			if len(parentCols) == 0 {
				if parent.RowidAlias >= 0 {
					parentCols = []string{parent.Columns[parent.RowidAlias].Name}
				} else {
					parentCols = append([]string(nil), parent.PKOrder...)
				}
			}
			err := db.scanTable(child, func(rowid int64, vals []Value) error {
				childVals, ok := valuesForColumns(child, vals, fk.ChildColumns)
				if !ok || len(childVals) == 0 {
					return nil
				}
				null := false
				for _, v := range childVals {
					if v.Kind == KindNull {
						null = true
					}
				}
				if null {
					return nil
				}
				found := false
				err := db.scanTable(parent, func(pid int64, pvals []Value) error {
					pvals = rowValuesWithRowid(parent, pid, pvals)
					key, ok := valuesForColumns(parent, pvals, parentCols)
					if !ok || len(key) != len(childVals) {
						return nil
					}
					for i := range key {
						if compareValues(key[i], childVals[i]) != 0 {
							return nil
						}
					}
					found = true
					return nil
				})
				if err != nil {
					return err
				}
				if !found {
					rid := Null()
					if !child.WithoutRowid {
						rid = Int(rowid)
					}
					data = append(data, []Value{Text(child.Name), rid, Text(parent.Name), Int(int64(fkid))})
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
	}
	return &Rows{cols: cols, data: data}, nil
}

func findTable(tables []*Table, name string) *Table {
	for _, t := range tables {
		if foldName(t.Name) == foldName(name) {
			return t
		}
	}
	return nil
}

func hasIndexName(indexes []*Index, name string) bool {
	for _, idx := range indexes {
		if foldName(idx.Name) == foldName(name) {
			return true
		}
	}
	return false
}

func (db *DB) viewColumnCount(name string) int {
	r, err := db.Query("SELECT * FROM " + quoteIdent(name) + " LIMIT 0")
	if err != nil {
		return 0
	}
	n := len(r.Columns())
	r.Close()
	return n
}

func (db *DB) applyHeapLimits() {
	soft := db.pragmaIntValue("soft_heap_limit")
	hard := db.pragmaIntValue("hard_heap_limit")
	limit := int64(math.MaxInt64)
	if soft > 0 {
		limit = soft
	}
	if hard > 0 && hard < limit {
		limit = hard
	}
	debug.SetMemoryLimit(limit)
}

func (db *DB) refreshDataVersion() {
	if db.path != "" && db.tx == nil && db.sqlTx == nil {
		_ = db.refreshForWriteForce()
	}
	cur := db.currentChangeCounter()
	if cur != db.dataVersionSeen {
		db.dataVersion++
		db.dataVersionSeen = cur
	}
}

func (db *DB) currentChangeCounter() uint32 {
	if db.path != "" {
		if w, ok, err := readWAL(db.path, db.pageSize); err == nil && ok && w != nil {
			page1 := make([]byte, w.sz)
			if got, err := w.readPage(1, page1); err == nil && got && len(page1) >= 28 {
				w.close()
				return binary.BigEndian.Uint32(page1[24:28])
			}
			w.close()
		}
	}
	if db.r != nil {
		var b [28]byte
		if _, err := db.r.ReadAt(b[:], 0); err == nil {
			return binary.BigEndian.Uint32(b[24:28])
		}
	}
	return db.hdr.FileChangeCounter
}

func (db *DB) setLockingMode(value string) error {
	v := strings.ToLower(strings.TrimSpace(value))
	if v != "normal" && v != "exclusive" {
		return fmt.Errorf("%w: locking_mode %s", ErrSyntax, value)
	}
	if v == db.lockingMode {
		if v == "exclusive" && !db.exclusiveHeld {
			return db.acquireExclusive()
		}
		return nil
	}
	if db.tx != nil || db.sqlTx != nil {
		return ErrBusy
	}
	if v == "exclusive" {
		if err := db.acquireExclusive(); err != nil {
			return err
		}
	} else if db.exclusiveHeld {
		if db.f != nil {
			_ = unlockFile(db.f)
		}
		if db.pathLock != nil {
			db.pathLock.mu.Unlock()
		}
		db.exclusiveHeld = false
	}
	db.lockingMode = v
	return nil
}

func (db *DB) acquireExclusive() error {
	if db.exclusiveHeld || db.f == nil || !db.writable {
		return nil
	}
	var pl *pathLock
	if db.pathLock != nil {
		if err := db.busyRetry(func() error {
			if !db.pathLock.mu.TryLock() {
				return ErrLocked
			}
			return nil
		}); err != nil {
			return err
		}
		pl = db.pathLock
	}
	if err := db.busyRetry(func() error { return lockFile(db.f, true) }); err != nil {
		if pl != nil {
			pl.mu.Unlock()
		}
		return err
	}
	db.exclusiveHeld = true
	return nil
}

// pragmaSetterSilent lists the pragmas whose setter form produces no rows in
// SQLite 3.54. SQLite returns the new value for a few setters only.
// applyPageSize changes the page size of an empty database, which is what PRAGMA page_size
// does. A database with content keeps its page size, and a size outside the library's range
// or a non power of two is ignored, both without an error, as in the C library.
func (db *DB) applyPageSize(n int) {
	if n < 512 || n > 65536 || n&(n-1) != 0 {
		return
	}
	if db.filePages > 1 || db.hdr.PageCount > 1 || len(db.tablesOrNil()) > 0 {
		return
	}
	if n == db.pageSize {
		return
	}
	db.hdr.PageSize = n
	db.pageSize = n
	db.usable = n - db.hdr.Reserved
	db.size = int64(db.filePages) * int64(n)
	db.cache = newPageCache(cacheBudget(n))
	if db.gens != nil {
		db.gens = newGenStore(cacheBudget(n) / n)
	}
	// The file holds one page, so it is rewritten at the new size: the header carries the
	// page size, and a reader derives everything else from it.
	if db.f == nil {
		return
	}
	page := make([]byte, n)
	encodeHeader(page, db.hdr)
	page[headerSize] = byte(pageLeafTable)
	binary.BigEndian.PutUint16(page[headerSize+5:], uint16(db.usable))
	if _, err := db.f.WriteAt(page, 0); err != nil {
		return
	}
	if err := db.f.Truncate(int64(n)); err != nil {
		return
	}
}

func pragmaSetterSilent(name string) bool {
	switch strings.ToLower(name) {
	case "foreign_keys", "recursive_triggers", "query_only", "synchronous",
		"cache_size", "temp_store", "auto_vacuum", "case_sensitive_like",
		"defer_foreign_keys", "ignore_check_constraints", "writable_schema",
		"user_version", "application_id", "page_size", "trusted_schema",
		"legacy_alter_table", "full_column_names", "short_column_names",
		"count_changes", "reverse_unordered_selects", "cache_spill",
		"cell_size_check", "checkpoint_fullfsync", "fullfsync",
		"empty_result_callbacks", "default_cache_size", "temp_store_directory",
		"read_uncommitted", "threads", "automatic_index":
		return true
	}
	return false
}

// withoutRowidPKTable returns the WITHOUT ROWID table whose implicit primary key
// index is called name, or nil.
func (db *DB) withoutRowidPKTable(name string) *Table {
	const prefix = "sqlite_autoindex_"
	fold := foldName(name)
	for _, t := range db.tablesOrNil() {
		if !t.WithoutRowid || t.RootPage == 0 {
			continue
		}
		if fold == foldName(prefix+t.Name+"_1") {
			return t
		}
	}
	return nil
}

// tablesOrNil returns the loaded tables, or nil when the schema is not loaded.
func (db *DB) tablesOrNil() []*Table {
	tables, err := db.tables()
	if err != nil {
		return nil
	}
	return tables
}

// PKColumnsForIndex lists the primary key columns as index entries.
func (t *Table) PKColumnsForIndex() []Column {
	out := make([]Column, 0, len(t.PKOrder))
	for _, name := range t.PKOrder {
		if ci := columnIndex(t, name); ci >= 0 {
			out = append(out, t.Columns[ci])
		}
	}
	return out
}

// indexInfoRows renders index_info or index_xinfo rows for a column list.
func (db *DB) indexInfoRows(table string, cols []Column, xinfo bool) (*Rows, error) {
	names := []string{"seqno", "cid", "name"}
	if xinfo {
		names = append(names, "desc", "coll", "key")
	}
	var data [][]Value
	for i, c := range cols {
		row := []Value{Int(int64(i)), Int(int64(i)), Text(c.Name)}
		if xinfo {
			d := 0
			if c.PKDesc {
				d = 1
			}
			coll := c.Collate
			if coll == "" {
				coll = "BINARY"
			}
			row = append(row, Int(int64(d)), Text(coll), Int(1))
		}
		data = append(data, row)
	}
	return &Rows{cols: names, data: data}, nil
}
