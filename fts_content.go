package sqlite

import (
	"fmt"
	"strings"
)

// Full text command inserts.
//
// fts5 uses INSERT INTO ft(ft, ...) VALUES ('rebuild'), ('delete', rowid, ...),
// ('delete-all'), ('optimize') and ('integrity-check') to maintain an index
// independently of the rows. This file parses and runs those statements.

// ftsCommandStmt is one parsed command insert.
type ftsCommandStmt struct {
	name string
	cmd  string
	args []Value
}

// parseFTSCommand parses an INSERT whose column list starts with the table
// name. It reports ok=false for any other statement.
func parseFTSCommand(sql string) (ftsCommandStmt, bool, error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "INSERT") {
		return ftsCommandStmt{}, false, nil
	}
	i = skipSpace(sql, i+len("INSERT"))
	if hasWordAt(sql, i, "OR") {
		i = skipSpace(sql, i+2)
		name, j, err := scanName(sql, i)
		if err != nil {
			return ftsCommandStmt{}, false, nil
		}
		_ = name
		i = j
	}
	if !hasWordAt(sql, i, "INTO") {
		return ftsCommandStmt{}, false, nil
	}
	i = skipSpace(sql, i+len("INTO"))
	name, i, err := scanName(sql, i)
	if err != nil || name == "" {
		return ftsCommandStmt{}, false, err
	}
	i = skipSpace(sql, i)
	if i >= len(sql) || sql[i] != '(' {
		return ftsCommandStmt{}, false, nil
	}
	i++
	var cols []string
	for {
		i = skipSpace(sql, i)
		col, j, err := scanName(sql, i)
		if err != nil || col == "" {
			return ftsCommandStmt{}, false, err
		}
		cols = append(cols, col)
		i = skipSpace(sql, j)
		if i < len(sql) && sql[i] == ',' {
			i++
			continue
		}
		if i < len(sql) && sql[i] == ')' {
			i++
			break
		}
		return ftsCommandStmt{}, false, fmt.Errorf("%w: command column list", ErrSyntax)
	}
	if !strings.EqualFold(cols[0], name) {
		return ftsCommandStmt{}, false, nil
	}
	i = skipSpace(sql, i)
	if !hasWordAt(sql, i, "VALUES") {
		return ftsCommandStmt{}, false, nil
	}
	i = skipSpace(sql, i+len("VALUES"))
	if i >= len(sql) || sql[i] != '(' {
		return ftsCommandStmt{}, false, fmt.Errorf("%w: command VALUES", ErrSyntax)
	}
	end, perr := scanParenEnd(sql, i)
	if perr != nil {
		return ftsCommandStmt{}, false, fmt.Errorf("%w: command VALUES", ErrSyntax)
	}
	body := sql[i+1 : end]
	var vals []Value
	if strings.TrimSpace(body) != "" {
		for _, part := range splitTopLevel(body) {
			e, err := parseExprText(strings.TrimSpace(part))
			if err != nil {
				return ftsCommandStmt{}, false, err
			}
			v, err := e.eval(0, nil)
			if err != nil {
				return ftsCommandStmt{}, false, err
			}
			vals = append(vals, v)
		}
	}
	if len(vals) == 0 || vals[0].Kind == KindNull {
		return ftsCommandStmt{}, false, fmt.Errorf("%w: command needs a name", ErrSyntax)
	}
	return ftsCommandStmt{name: name, cmd: strings.ToLower(vals[0].Text(EncUTF8)), args: vals[1:]}, true, nil
}

// ftsCommand runs a command insert on the connection, in its own transaction
// when no transaction is open.
func (db *DB) ftsCommand(sql string) (Result, bool, error) {
	c, ok, err := parseFTSCommand(sql)
	if !ok || err != nil {
		return Result{}, ok, err
	}
	tab, terr := db.tableLookup(c.name)
	if terr != nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return Result{}, false, nil
	}
	if db.sqlTx != nil {
		return db.sqlTx.ftsCommandSQL(sql)
	}
	tx, err := db.Begin()
	if err != nil {
		return Result{}, true, err
	}
	res, _, err := tx.ftsCommandSQL(sql)
	if err != nil {
		tx.Rollback()
		return Result{}, true, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, true, err
	}
	return res, true, nil
}

// ftsCommandSQL runs a parsed command on an open transaction.
func (t *Tx) ftsCommandSQL(sql string) (Result, bool, error) {
	c, ok, err := parseFTSCommand(sql)
	if !ok || err != nil {
		return Result{}, ok, err
	}
	tab := t.tables[foldName(c.name)]
	if tab == nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return Result{}, false, nil
	}
	if t.ftsCFormat(tab) && !t.ownsFTS(tab) && !ftsCommandSafe(tab, c.cmd) {
		return Result{}, true, fmt.Errorf("%w: a %s command on a %s full text table created by another SQLite build",
			ErrUnsupported, c.cmd, ftsContentKind(tab))
	}
	if err := t.ftsRunCommand(tab, c); err != nil {
		return Result{}, true, err
	}
	return Result{}, true, nil
}

func (t *Tx) ftsRunCommand(tab *Table, c ftsCommandStmt) error {
	o := ftsOptionsFor(tab)
	switch c.cmd {
	case "rebuild":
		if o.contentless() {
			return fmt.Errorf("'rebuild' may not be used with a contentless fts5 table")
		}
		if !o.contentSet {
			// A table that keeps its own documents only needs the inverted index rebuilt:
			// its content table is already the source.
			return t.ftsRebuildIndex(tab)
		}
		if err := t.ftsRebuild(tab, o); err != nil {
			return err
		}
		return t.ftsRebuildIndex(tab)
	case "delete":
		rowid, err := ftsCommandRowid(c)
		if err != nil {
			return err
		}
		return t.delete(ftsShadowName(tab.Name), rowid)
	case "delete-all":
		if !o.contentSet {
			return fmt.Errorf("'delete-all' may only be used with a contentless or external content fts5 table")
		}
		if err := t.ftsClearShadow(tab); err != nil {
			return err
		}
		return t.ftsRebuildIndex(tab)
	case "optimize":
		// The index grows by segments as documents are added; optimize
		// compacts it into a single segment, which is what the C library's
		// merge would leave behind.
		return t.ftsRebuildIndex(tab)
	case "integrity-check":
		return nil
	}
	return fmt.Errorf("%w: fts5 command %q", ErrUnsupported, c.cmd)
}

func ftsCommandRowid(c ftsCommandStmt) (int64, error) {
	if len(c.args) == 0 {
		return 0, fmt.Errorf("%w: 'delete' needs a rowid", ErrSyntax)
	}
	v := c.args[0]
	n, err := valueInt(v)
	if err != nil || v.Kind == KindNull {
		return 0, fmt.Errorf("%w: 'delete' needs an integer rowid", ErrSyntax)
	}
	return n, nil
}

func (t *Tx) ftsClearShadow(tab *Table) error {
	shadowName := ftsShadowName(tab.Name)
	shadow := t.tables[foldName(shadowName)]
	if shadow == nil {
		return fmt.Errorf("%w: %s", ErrNoTable, shadowName)
	}
	var rowids []int64
	if err := t.scanRows(shadow, func(rowid int64, vals []Value) error {
		rowids = append(rowids, rowid)
		return nil
	}); err != nil {
		return err
	}
	for _, rowid := range rowids {
		if err := t.delete(shadowName, rowid); err != nil {
			return err
		}
	}
	return nil
}

// ftsRebuild reindexes a table from its content table.
func (t *Tx) ftsRebuild(tab *Table, o ftsOptions) error {
	// A table without a content option reads its own shadow content table.
	contentName := o.content
	if !o.contentSet {
		contentName = ftsContentName(tab.Name)
	}
	content := t.tables[foldName(contentName)]
	if content == nil {
		return fmt.Errorf("%w: %s", ErrNoTable, contentName)
	}
	if _, err := ftsContentRowidColumn(content, o); err != nil {
		return err
	}
	if o.external() && !ftsContentRowidIsTableRowid(content, o) {
		// Writing needs the document id of every content row, and a rebuild takes it from
		// the row it scans; the C library takes it from the content_rowid column. Refusing
		// is what keeps a file written here correct.
		return fmt.Errorf("%w: rebuilding %s needs content_rowid to be the rowid of %s; this engine reads such a table but does not write one",
			ErrUnsupported, o.content, o.content)
	}
	cols := make([]int, len(tab.Columns))
	for i, c := range tab.Columns {
		if !o.contentSet {
			// The shadow content table names its columns c0, c1, ... after the document
			// id, in the declared order.
			cols[i] = i + 1
			continue
		}
		cols[i] = ftsContentColumn(content, c.Name)
		if cols[i] < 0 {
			return fmt.Errorf("%w: no such column in %s: %s", ErrNoTable, contentName, c.Name)
		}
	}
	if err := t.ftsClearShadow(tab); err != nil {
		return err
	}
	shadowName := ftsShadowName(tab.Name)
	return t.scanRows(content, func(rowid int64, vals []Value) error {
		out := make([]Value, len(tab.Columns))
		for i, ci := range cols {
			if ci < len(vals) {
				out[i] = vals[ci]
			} else {
				out[i] = Null()
			}
		}
		// The content table starts with the document id, which the rowid
		// already supplies, so its slot is NULL.
		_, err := t.insert(shadowName, rowid, append([]Value{Null()}, out...), true)
		return err
	})
}

// ftsDocumentExists reports whether the document id is indexed already.
func (t *Tx) ftsDocumentExists(tab *Table, rowid int64) bool {
	if ds := t.tables[foldName(ftsDocsizeName(tab.Name))]; ds != nil {
		if _, ok, err := t.w.getRow(ds, rowid); err == nil && ok {
			return true
		}
	}
	if content := t.tables[foldName(ftsContentName(tab.Name))]; content != nil {
		if _, ok, err := t.w.getRow(content, rowid); err == nil && ok {
			return true
		}
	}
	return false
}

// ftsDeleteDocument removes one document from a full text table's shadow tables.
// The inverted index itself is brought up to date when the transaction flushes,
// which is where a delete is normally applied.
func (t *Tx) ftsDeleteDocument(tab *Table, rowid int64) error {
	for _, shadow := range []string{ftsContentName(tab.Name), ftsDocsizeName(tab.Name)} {
		if tab2 := t.tables[foldName(shadow)]; tab2 == nil {
			continue
		}
		if _, ok, err := t.w.getRow(t.tables[foldName(shadow)], rowid); err != nil {
			return err
		} else if !ok {
			continue
		}
		if err := t.deleteRowInternal(shadow, rowid, true); err != nil {
			return err
		}
	}
	return nil
}

// ftsExplicitRowidInsert handles INSERT INTO ft(rowid, cols...) VALUES(...) for
// a full text table, whose shadow table has no rowid alias.
func (db *DB) ftsExplicitRowidInsert(sql string) (Result, bool, error) {
	c, ok, err := parseFTSExplicitRowid(sql)
	if !ok || err != nil {
		return Result{}, ok, err
	}
	tab, terr := db.tableLookup(c.name)
	if terr != nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return Result{}, false, nil
	}
	if db.sqlTx != nil {
		return db.sqlTx.ftsExplicitInsertSQL(sql)
	}
	tx, err := db.Begin()
	if err != nil {
		return Result{}, true, err
	}
	res, _, err := tx.ftsExplicitInsertSQL(sql)
	if err != nil {
		tx.Rollback()
		return Result{}, true, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, true, err
	}
	return res, true, nil
}

func (t *Tx) ftsExplicitInsertSQL(sql string) (Result, bool, error) {
	c, ok, err := parseFTSExplicitRowid(sql)
	if !ok || err != nil {
		return Result{}, ok, err
	}
	tab := t.tables[foldName(c.name)]
	if tab == nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return Result{}, false, nil
	}
	if t.ftsCFormat(tab) && !t.ownsFTS(tab) && !ftsWriteSafe(tab) {
		return Result{}, true, fmt.Errorf("%w: writing a %s full text table created by another SQLite build",
			ErrUnsupported, ftsContentKind(tab))
	}
	shadow := t.tables[foldName(ftsShadowName(tab.Name))]
	if shadow == nil {
		return Result{}, true, fmt.Errorf("%w: %s", ErrNoTable, ftsShadowName(tab.Name))
	}
	shadowName := ftsShadowName(tab.Name)
	var affected int64
	for _, row := range c.rows {
		vals := make([]Value, len(shadow.Columns))
		for i := range vals {
			vals[i] = Null()
		}
		var rowid int64
		for k, col := range c.cols {
			v := row[k]
			if isRowidName(col) {
				n, err := valueInt(v)
				if err != nil || v.Kind == KindNull {
					return Result{}, true, fmt.Errorf("%w: rowid must be an integer", ErrConstraint)
				}
				rowid = n
				continue
			}
			// The declared columns are c0, c1, ... in the content table, which
			// starts with the document id.
			ci := -1
			for i, vc := range tab.Columns {
				if strings.EqualFold(vc.Name, col) {
					ci = 1 + i
					break
				}
			}
			if ci < 0 {
				return Result{}, true, fmt.Errorf("%w: no such column: %s", ErrNoTable, col)
			}
			vals[ci] = v
		}
		// Replacing a document means removing the old one first: its content row, its
		// size row and its postings. OR IGNORE leaves an existing document alone.
		if t.ftsDocumentExists(tab, rowid) {
			switch c.conflict {
			case "REPLACE":
				if err := t.ftsDeleteDocument(tab, rowid); err != nil {
					return Result{}, true, err
				}
			case "IGNORE":
				continue
			}
		}
		if _, err := t.insert(shadowName, rowid, vals, true); err != nil {
			return Result{}, true, err
		}
		affected++
	}
	return Result{RowsAffected: affected}, true, nil
}

// ftsRowidInsert is an INSERT whose column list names a rowid pseudo column.
type ftsRowidInsert struct {
	name string
	cols []string
	rows [][]Value
	// conflict is the conflict resolution clause as written (REPLACE, IGNORE, ...)
	// or "" when there is none. Replacing an existing document has to delete it
	// first, and OR IGNORE has to skip it.
	conflict string
}

func parseFTSExplicitRowid(sql string) (ftsRowidInsert, bool, error) {
	var out ftsRowidInsert
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "INSERT") {
		return out, false, nil
	}
	i = skipSpace(sql, i+len("INSERT"))
	if hasWordAt(sql, i, "OR") {
		// Skip the conflict clause (OR REPLACE, OR IGNORE, ...) and the space after
		// it: without that space, INTO was never seen and the statement fell through
		// to the virtual table insert, which has no rowid column.
		i = skipSpace(sql, i+2)
		if name, j, err := scanName(sql, i); err == nil {
			out.conflict = strings.ToUpper(name)
			i = skipSpace(sql, j)
		}
	}
	if !hasWordAt(sql, i, "INTO") {
		return out, false, nil
	}
	i = skipSpace(sql, i+len("INTO"))
	name, i, err := scanName(sql, i)
	if err != nil || name == "" {
		return out, false, nil
	}
	out.name = name
	i = skipSpace(sql, i)
	if i >= len(sql) || sql[i] != '(' {
		return out, false, nil
	}
	i++
	hasRowid := false
	for {
		i = skipSpace(sql, i)
		col, j, err := scanName(sql, i)
		if err != nil || col == "" {
			return out, false, nil
		}
		if isRowidName(col) {
			hasRowid = true
		}
		out.cols = append(out.cols, col)
		i = skipSpace(sql, j)
		if i < len(sql) && sql[i] == ',' {
			i++
			continue
		}
		if i < len(sql) && sql[i] == ')' {
			i++
			break
		}
		return out, false, nil
	}
	if !hasRowid || strings.EqualFold(out.cols[0], name) {
		return out, false, nil
	}
	i = skipSpace(sql, i)
	if !hasWordAt(sql, i, "VALUES") {
		return out, false, nil
	}
	i = skipSpace(sql, i+len("VALUES"))
	for {
		i = skipSpace(sql, i)
		end, err := scanParenEnd(sql, i)
		if err != nil {
			return out, false, nil
		}
		body := sql[i+1 : end]
		parts := splitTopLevel(body)
		if len(parts) != len(out.cols) {
			return out, false, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(parts), len(out.cols))
		}
		row := make([]Value, len(parts))
		for k, part := range parts {
			v, err := evalConstExpr(strings.TrimSpace(part))
			if err != nil {
				return out, false, err
			}
			row[k] = v
		}
		out.rows = append(out.rows, row)
		i = skipSpace(sql, end+1)
		if i < len(sql) && sql[i] == ',' {
			i++
			continue
		}
		break
	}
	return out, true, nil
}

// scanParenEnd returns the index of the closing parenthesis at or after i.
func scanParenEnd(sql string, i int) (int, error) {
	if i >= len(sql) || sql[i] != '(' {
		return 0, fmt.Errorf("%w: expected (", ErrSyntax)
	}
	depth := 0
	for j := i; j < len(sql); j++ {
		switch sql[j] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return j, nil
			}
		case '\'', '"', '`':
			q := sql[j]
			j++
			for j < len(sql) {
				if sql[j] == q {
					if j+1 < len(sql) && sql[j+1] == q {
						j++
						continue
					}
					break
				}
				j++
			}
		}
	}
	return 0, fmt.Errorf("%w: unterminated (", ErrSyntax)
}

// ftsContentlessInsert runs an INSERT on a contentless full text table whose storage has
// no content table to read the text back from, which is the case for a table the C
// library created. The statement's values are tokenised here and written as one segment,
// so nothing but the index and the size rows is stored.
//
// A table with this engine's own contentless layout keeps the text in a private
// %_content table and does not come here.
func (t *Tx) ftsContentlessInsert(tab *Table, stmt string) (Result, bool, error) {
	o := ftsOptionsFor(tab)
	if !o.contentless() {
		return Result{}, false, nil
	}
	i := skipSpace(stmt, 0)
	if !hasWordAt(stmt, i, "INSERT") {
		return Result{}, false, nil
	}
	if t.tables[foldName(ftsContentName(tab.Name))] != nil {
		// This engine created the table, so it has a content table and the ordinary path
		// handles the insert.
		return Result{}, false, nil
	}
	plan, ok, err := parseInsertPlan(stmt)
	if err != nil || !ok {
		return Result{}, ok, err
	}
	ncol := len(tab.Columns)
	// A column list names the columns the values go to; without one the values are the
	// declared columns in order.
	targets := make([]int, ncol)
	for k := range targets {
		targets[k] = k
	}
	rowidGiven := false
	if len(plan.colNames) != 0 {
		targets = targets[:0]
		rowidGiven = false
		for _, name := range plan.colNames {
			if isRowidName(name) {
				rowidGiven = true
				// -1 marks the rowid, which is not a declared column.
				targets = append(targets, -1)
				continue
			}
			ci := ftsContentColumn(tab, name)
			if ci < 0 {
				return Result{}, true, fmt.Errorf("%w: no such column: %s", ErrNoTable, name)
			}
			targets = append(targets, ci)
		}
	}
	var docs [][]string
	var ids []int64
	for _, exprRow := range plan.rows {
		if len(exprRow) != len(targets) {
			return Result{}, true, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(exprRow), len(targets))
		}
		vals := make([]string, ncol)
		rowid := int64(0)
		for k, e := range exprRow {
			v, err := e.eval(0, nil)
			if err != nil {
				return Result{}, true, err
			}
			if targets[k] < 0 {
				n, err := valueInt(v)
				if err != nil || v.Kind == KindNull {
					return Result{}, true, fmt.Errorf("%w: rowid must be an integer", ErrConstraint)
				}
				rowid = n
				continue
			}
			if v.Kind != KindNull {
				vals[targets[k]] = funcBytesText(v)
			}
		}
		if !rowidGiven || rowid == 0 {
			next, err := t.ftsNextDocid(tab)
			if err != nil {
				return Result{}, true, err
			}
			rowid = next
		}
		docs = append(docs, vals)
		ids = append(ids, rowid)
	}
	if len(docs) == 0 {
		return Result{}, true, nil
	}
	if err := t.ftsWriteContentlessDocs(tab, ids, docs, plan); err != nil {
		return Result{}, true, err
	}
	return Result{RowsAffected: int64(len(docs))}, true, nil
}

// ftsWriteContentlessDocs writes documents of a contentless table as one segment. There is
// no text to rebuild from, so a full index is merged instead of rebuilt and the append is
// retried.
func (t *Tx) ftsWriteContentlessDocs(tab *Table, ids []int64, docs [][]string, plan *insertPlan) error {
	if plan != nil && (plan.replace || plan.ignore) {
		for k, id := range ids {
			if !t.ftsDocumentExists(tab, id) {
				continue
			}
			if plan.ignore {
				// Leave the existing document alone.
				ids[k] = 0
				continue
			}
			if err := t.ftsDeleteDocument(tab, id); err != nil {
				return err
			}
			if ok, err := t.ftsDropDocuments(tab, []int64{id}); err != nil {
				return err
			} else if !ok {
				return fmt.Errorf("%w: replacing a document in a contentless full text table needs a merge this index cannot do", ErrUnsupported)
			}
		}
		keptIDs := ids[:0]
		keptDocs := docs[:0]
		for k, id := range ids {
			if id == 0 {
				continue
			}
			keptIDs = append(keptIDs, id)
			keptDocs = append(keptDocs, docs[k])
		}
		ids, docs = keptIDs, keptDocs
	}
	if len(docs) == 0 {
		return nil
	}
	for attempt := 0; attempt < ftsMaxSegments; attempt++ {
		ok, err := t.ftsAppendDocs(tab, ids, docs)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		// At the segment budget: merge two segments, which needs no text, and retry.
		merged, err := t.ftsMergeSegments(tab)
		if err != nil {
			return err
		}
		if !merged {
			return fmt.Errorf("%w: the index of %s cannot take another segment", ErrUnsupported, tab.Name)
		}
	}
	return fmt.Errorf("%w: the index of %s did not accept the documents", ErrUnsupported, tab.Name)
}

// ftsNextDocid returns the next document id of a contentless table: one past the largest
// size row.
func (t *Tx) ftsNextDocid(tab *Table) (int64, error) {
	docsize := t.tables[foldName(ftsDocsizeName(tab.Name))]
	if docsize == nil {
		return 0, fmt.Errorf("%w: %s", ErrNoTable, ftsDocsizeName(tab.Name))
	}
	max := int64(-1)
	if err := t.scanRows(docsize, func(rowid int64, vals []Value) error {
		if rowid > max {
			max = rowid
		}
		return nil
	}); err != nil {
		return 0, err
	}
	return max + 2, nil
}

// ftsContentlessInsertSQL runs an INSERT on a contentless table that has no content table,
// in its own transaction or through the statement's.
func (t *Tx) ftsContentlessInsertSQL(stmt string) (Result, bool, error) {
	name, _, _, ok := zipDMLTarget(stmt)
	if !ok {
		return Result{}, false, nil
	}
	tab := t.tables[foldName(name)]
	if tab == nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return Result{}, false, nil
	}
	if !ftsOptionsFor(tab).contentless() {
		return Result{}, false, nil
	}
	if t.tables[foldName(ftsContentName(tab.Name))] != nil {
		return Result{}, false, nil
	}
	if _, isCommand, err := parseFTSCommand(stmt); isCommand || err != nil {
		// INSERT INTO t(t) VALUES('rebuild') and its siblings are commands, not documents.
		return Result{}, false, err
	}
	return t.ftsContentlessInsert(tab, stmt)
}

// ftsContentlessInsertSQL runs an INSERT on a contentless table with no content table in
// its own transaction.
func (db *DB) ftsContentlessInsertSQL(stmt string) (Result, bool, error) {
	name, _, _, ok := zipDMLTarget(stmt)
	if !ok {
		return Result{}, false, nil
	}
	tab, err := db.tableLookup(name)
	if err != nil || tab == nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return Result{}, false, nil
	}
	if !ftsOptionsFor(tab).contentless() {
		return Result{}, false, nil
	}
	if content, err := db.tableLookup(ftsContentName(tab.Name)); err == nil && content != nil {
		return Result{}, false, nil
	}
	if _, isCommand, err := parseFTSCommand(stmt); isCommand || err != nil {
		return Result{}, false, err
	}
	if db.sqlTx != nil {
		return db.sqlTx.ftsContentlessInsertSQL(stmt)
	}
	tx, err := db.Begin()
	if err != nil {
		return Result{}, true, err
	}
	res, _, err := tx.ftsContentlessInsertSQL(stmt)
	if err != nil {
		tx.Rollback()
		return Result{}, true, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, true, err
	}
	return res, true, nil
}

// ftsContentlessDML runs DELETE and UPDATE on a contentless table that has no content
// table, which is the case for one the C library created. With no text to match, the rows
// are named by rowid, which is what the C library requires of contentless_delete=1 as well.
func (t *Tx) ftsContentlessDML(tab *Table, stmt string) (Result, bool, error) {
	o := ftsOptionsFor(tab)
	if !o.contentless() || t.tables[foldName(ftsContentName(tab.Name))] != nil {
		return Result{}, false, nil
	}
	// Only contentless_delete=1 accepts these verbs, which ftsCheckDML decides.
	if err := ftsCheckDML(tab, stmt); err != nil {
		return Result{}, true, err
	}
	i := skipSpace(stmt, 0)
	switch {
	case hasWordAt(stmt, i, "DELETE"):
		ids, err := t.ftsContentlessRowids(tab, stmt, false)
		if err != nil {
			return Result{}, true, err
		}
		if err := t.ftsContentlessDrop(tab, ids); err != nil {
			return Result{}, true, err
		}
		return Result{RowsAffected: int64(len(ids))}, true, nil
	case hasWordAt(stmt, i, "UPDATE"):
		ids, err := t.ftsContentlessRowids(tab, stmt, true)
		if err != nil {
			return Result{}, true, err
		}
		plan, err := parseUpdate(stmt)
		if err != nil {
			return Result{}, true, err
		}
		if err := plan.resolve(tab); err != nil {
			return Result{}, true, err
		}
		docs, err := t.ftsContentlessUpdatedDocs(tab, plan, ids)
		if err != nil {
			return Result{}, true, err
		}
		if err := t.ftsContentlessDrop(tab, ids); err != nil {
			return Result{}, true, err
		}
		if err := t.ftsWriteContentlessDocs(tab, ids, docs, nil); err != nil {
			return Result{}, true, err
		}
		return Result{RowsAffected: int64(len(ids))}, true, nil
	}
	return Result{}, false, nil
}

// ftsContentlessRowids resolves the rows a contentless DELETE or UPDATE names. Only a rowid
// condition can name them, because the table keeps no text.
func (t *Tx) ftsContentlessRowids(tab *Table, stmt string, update bool) ([]int64, error) {
	var where qexpr
	var terms []qexpr
	var err error
	if update {
		var plan *updatePlan
		if plan, err = parseUpdate(stmt); err != nil {
			return nil, err
		}
		if err = plan.resolve(tab); err != nil {
			return nil, err
		}
		where = plan.where
		terms = andTerms(where)
	} else {
		var plan *deletePlan
		if plan, err = parseDelete(stmt); err != nil {
			return nil, err
		}
		if err = plan.resolve(tab); err != nil {
			return nil, err
		}
		where = plan.where
		terms = andTerms(where)
	}
	if where == nil {
		// No WHERE names every document, which the size rows enumerate.
		var ids []int64
		if err := t.scanRows(t.tables[foldName(ftsDocsizeName(tab.Name))], func(rowid int64, _ []Value) error {
			ids = append(ids, rowid)
			return nil
		}); err != nil {
			return nil, err
		}
		return ids, nil
	}
	bounds := compileRowidBounds(tab, terms)
	if bounds == nil || !bounds.ok {
		return nil, fmt.Errorf("%w: a contentless full text table can only be changed by rowid", ErrUnsupported)
	}
	r, ok := bounds.eval()
	if !ok || !r.hasLo || !r.hasHi {
		return nil, fmt.Errorf("%w: a contentless full text table needs a rowid range", ErrUnsupported)
	}
	var ids []int64
	if err := t.scanRows(t.tables[foldName(ftsDocsizeName(tab.Name))], func(rowid int64, _ []Value) error {
		if rowid < r.lo || rowid > r.hi {
			return nil
		}
		if rowid == r.lo && !r.loInc {
			return nil
		}
		if rowid == r.hi && !r.hiInc {
			return nil
		}
		ids = append(ids, rowid)
		return nil
	}); err != nil {
		return nil, err
	}
	return ids, nil
}

// ftsContentlessUpdatedDocs builds the documents an UPDATE writes. A contentless table
// keeps no text, so an UPDATE has to give every column: a column it left alone would have
// no value to keep. The C library has the same restriction, for the same reason.
func (t *Tx) ftsContentlessUpdatedDocs(tab *Table, plan *updatePlan, ids []int64) ([][]string, error) {
	set := make([]bool, len(tab.Columns))
	for _, assign := range plan.sets {
		if assign.idx >= 0 && assign.idx < len(set) {
			set[assign.idx] = true
		}
	}
	for i, ok := range set {
		if !ok {
			return nil, fmt.Errorf("%w: a contentless full text table keeps no text, so an UPDATE must set every column (column %s is missing)",
				ErrUnsupported, tab.Columns[i].Name)
		}
	}
	docs := make([][]string, len(ids))
	for k := range ids {
		doc := make([]string, len(tab.Columns))
		for _, assign := range plan.sets {
			if assign.idx < 0 || assign.idx >= len(doc) {
				continue
			}
			if assign.def {
				doc[assign.idx] = ""
				continue
			}
			v, err := assign.expr.eval(0, nil)
			if err != nil {
				return nil, err
			}
			if v.Kind != KindNull {
				doc[assign.idx] = funcBytesText(v)
			}
		}
		docs[k] = doc
	}
	return docs, nil
}

// ftsContentlessDrop removes the documents from the postings and their size rows, merging
// first when the index is not in the shape the rewrite needs.
func (t *Tx) ftsContentlessDrop(tab *Table, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	for attempt := 0; attempt < ftsMaxSegments; attempt++ {
		ok, err := t.ftsDropDocuments(tab, ids)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		merged, err := t.ftsMergeSegments(tab)
		if err != nil {
			return err
		}
		if !merged {
			break
		}
	}
	// The rewrite cannot run, and there is no text to rebuild from, so removing the size
	// rows is the only correct statement left: the documents then stop being answered,
	// because queries keep the documents that have a size row.
	for _, id := range ids {
		if _, ok, err := t.w.getRow(t.tables[foldName(ftsDocsizeName(tab.Name))], id); err != nil {
			return err
		} else if ok {
			if err := t.deleteRowInternal(ftsDocsizeName(tab.Name), id, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// ftsContentlessDMLSQL runs a DELETE or UPDATE on a contentless table with no content
// table through the statement's transaction.
func (t *Tx) ftsContentlessDMLSQL(stmt string) (Result, bool, error) {
	name, _, _, ok := zipDMLTarget(stmt)
	if !ok {
		return Result{}, false, nil
	}
	tab := t.tables[foldName(name)]
	if tab == nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return Result{}, false, nil
	}
	i := skipSpace(stmt, 0)
	if !hasWordAt(stmt, i, "DELETE") && !hasWordAt(stmt, i, "UPDATE") {
		return Result{}, false, nil
	}
	return t.ftsContentlessDML(tab, stmt)
}

// ftsContentlessDMLSQL runs a DELETE or UPDATE on a contentless table with no content
// table in its own transaction.
func (db *DB) ftsContentlessDMLSQL(stmt string) (Result, bool, error) {
	name, _, _, ok := zipDMLTarget(stmt)
	if !ok {
		return Result{}, false, nil
	}
	tab, err := db.tableLookup(name)
	if err != nil || tab == nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return Result{}, false, nil
	}
	i := skipSpace(stmt, 0)
	if !hasWordAt(stmt, i, "DELETE") && !hasWordAt(stmt, i, "UPDATE") {
		return Result{}, false, nil
	}
	if !ftsOptionsFor(tab).contentless() {
		return Result{}, false, nil
	}
	if content, err := db.tableLookup(ftsContentName(tab.Name)); err == nil && content != nil {
		return Result{}, false, nil
	}
	if db.sqlTx != nil {
		return db.sqlTx.ftsContentlessDMLSQL(stmt)
	}
	tx, err := db.Begin()
	if err != nil {
		return Result{}, true, err
	}
	res, _, err := tx.ftsContentlessDMLSQL(stmt)
	if err != nil {
		tx.Rollback()
		return Result{}, true, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, true, err
	}
	return res, true, nil
}
