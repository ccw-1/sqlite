package sqlite

import (
	"fmt"
	"strings"
)

func isAlterTable(sql string) bool {
	i := skipSpace(sql, 0)
	return hasWordAt(sql, i, "ALTER") && hasWordAt(sql, skipSpace(sql, i+5), "TABLE")
}

func parseAlterAdd(sql string) (name, def string, err error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "ALTER") {
		return "", "", fmt.Errorf("%w: expected ALTER", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	if !hasWordAt(sql, i, "TABLE") {
		return "", "", fmt.Errorf("%w: expected TABLE", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	name, i, err = scanName(sql, i)
	if err != nil {
		return "", "", err
	}
	i = skipSpace(sql, i)
	if !hasWordAt(sql, i, "ADD") {
		return "", "", fmt.Errorf("%w: only ADD COLUMN is supported", ErrUnsupported)
	}
	i = skipSpace(sql, i+3)
	if hasWordAt(sql, i, "COLUMN") {
		i = skipSpace(sql, i+6)
	}
	def = strings.TrimSpace(sql[i:])
	if def == "" {
		return "", "", fmt.Errorf("%w: ADD COLUMN needs a definition", ErrSyntax)
	}
	if strings.HasSuffix(def, ";") {
		def = strings.TrimSpace(strings.TrimSuffix(def, ";"))
	}
	return name, def, nil
}

func (db *DB) AlterTableAddColumn(sql string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.AlterTableAddColumn(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) AlterTableAddColumn(sql string) error {
	name, def, err := parseAlterAdd(sql)
	if err != nil {
		return err
	}
	tab, ok := t.tables[foldName(name)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoTable, name)
	}
	if tab.WithoutRowid {
		return fmt.Errorf("%w: ALTER on WITHOUT ROWID table", ErrUnsupported)
	}
	cols, cons, _, _, err := ParseCreateTableFull("CREATE TABLE x(" + def + ")")
	if err != nil || len(cols) != 1 || len(cons) != 0 {
		return fmt.Errorf("%w: ADD COLUMN definition", ErrSyntax)
	}
	c := cols[0]
	if c.Generated != "" || c.Unique || c.PK || c.Autoincrement || c.Stored {
		return fmt.Errorf("%w: ADD COLUMN constraint", ErrUnsupported)
	}
	if tab.Strict && !validStrictType(c.Type) {
		return fmt.Errorf("%w: STRICT type %q", ErrUnsupported, c.Type)
	}
	for _, old := range tab.Columns {
		if strings.EqualFold(old.Name, c.Name) {
			return fmt.Errorf("%w: duplicate column %s", ErrConstraint, c.Name)
		}
	}
	var rows []struct {
		id   int64
		vals []Value
	}
	if err := t.w.scanTable(tab, func(id int64, vals []Value) error {
		rows = append(rows, struct {
			id   int64
			vals []Value
		}{id, append([]Value(nil), vals...)})
		return nil
	}); err != nil {
		return err
	}
	if c.NotNull && c.Default == "" && len(rows) > 0 {
		return fmt.Errorf("%w: NOT NULL ADD COLUMN needs a default", ErrConstraint)
	}
	var defVal Value
	if c.Default != "" {
		defVal, err = evalConstExpr(c.Default)
		if err != nil {
			return err
		}
	}
	newTab := *tab
	newTab.Columns = append(append([]Column(nil), tab.Columns...), c)
	if c.Check != "" {
		newTab.Checks = append(append([]string(nil), tab.Checks...), c.Check)
	}
	if c.References != nil {
		fk := *c.References
		fk.ChildColumns = []string{c.Name}
		newTab.ForeignKeys = append(append([]ForeignKey(nil), tab.ForeignKeys...), fk)
	}
	newTab.SQL = addColumnSQL(tab.SQL, def)
	newTab.checkExprs = nil
	newTab.genExprs = nil
	newTab.prepareExprs()
	key := foldName(tab.Name)
	t.tables[key] = &newTab
	oldIgnore := t.ignoreChecks
	t.ignoreChecks = true
	for _, row := range rows {
		nv := append(append([]Value(nil), row.vals...), defVal)
		if err := t.updateRow(newTab.Name, row.id, row.id, nv); err != nil {
			t.ignoreChecks = oldIgnore
			t.tables[key] = tab
			return err
		}
	}
	t.ignoreChecks = oldIgnore
	if err := t.updateSchemaTableSQL(tab.Name, newTab.SQL); err != nil {
		t.tables[key] = tab
		return err
	}
	return nil
}

func addColumnSQL(sql, def string) string {
	idx := strings.LastIndexByte(sql, ')')
	if idx < 0 {
		return sql
	}
	return strings.TrimSpace(sql[:idx]) + ", " + strings.TrimSpace(def) + sql[idx:]
}

func (t *Tx) updateSchemaTableSQL(name, newSQL string) error {
	schema := &Table{RowidAlias: -1, ColumnsOK: true}
	schema.RootPage = 1
	var rowid int64
	var vals []Value
	err := t.w.scanTable(schema, func(id int64, v []Value) error {
		if len(v) >= 5 && v[0].Text(EncUTF8) == "table" && v[1].Text(EncUTF8) == name {
			rowid = id
			vals = append([]Value(nil), v...)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if vals == nil {
		return fmt.Errorf("%w: schema row for %s", ErrNoRow, name)
	}
	vals[4] = Text(newSQL)
	rec := encodeRecord(vals)
	cell, err := t.w.buildLeafCell(rowid, rec)
	if err != nil {
		return err
	}
	if err := t.w.deleteRow(1, rowid, schema); err != nil {
		return err
	}
	if err := t.w.insertTable(1, rowid, cell); err != nil {
		return err
	}
	return nil
}

func parseAlterRename(sql string) (oldName, newName string, err error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "ALTER") {
		return "", "", fmt.Errorf("%w: expected ALTER", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	if !hasWordAt(sql, i, "TABLE") {
		return "", "", fmt.Errorf("%w: expected TABLE", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	oldName, i, err = scanName(sql, i)
	if err != nil {
		return "", "", err
	}
	i = skipSpace(sql, i)
	if !hasWordAt(sql, i, "RENAME") {
		return "", "", fmt.Errorf("%w: expected RENAME", ErrUnsupported)
	}
	i = skipSpace(sql, i+6)
	if hasWordAt(sql, i, "COLUMN") {
		return "", "", fmt.Errorf("%w: RENAME COLUMN", ErrUnsupported)
	}
	if !hasWordAt(sql, i, "TO") {
		return "", "", fmt.Errorf("%w: expected TO", ErrSyntax)
	}
	i = skipSpace(sql, i+2)
	newName, i, err = scanName(sql, i)
	if err != nil {
		return "", "", err
	}
	return oldName, newName, nil
}

func (db *DB) AlterTableRename(sql string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.AlterTableRename(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) AlterTableRename(sql string) error {
	oldName, newName, err := parseAlterRename(sql)
	if err != nil {
		return err
	}
	oldKey := foldName(oldName)
	tab := t.tables[oldKey]
	if tab == nil {
		return fmt.Errorf("%w: %s", ErrNoTable, oldName)
	}
	if foldName(newName) == oldKey {
		return nil
	}
	if t.tables[foldName(newName)] != nil || t.views[foldName(newName)] != nil {
		return fmt.Errorf("%w: %s already exists", ErrConstraint, newName)
	}
	legacy := t.db != nil && t.db.pragmaIntValue("legacy_alter_table") != 0
	newSQL := renameCreateTableSQL(tab.SQL, oldName, newName)
	if err := t.updateSchemaRow(tab.Name, "table", newName, newName, newSQL); err != nil {
		return err
	}
	tab.Name = newName
	tab.TblName = newName
	tab.SQL = newSQL
	delete(t.tables, oldKey)
	t.tables[foldName(newName)] = tab
	if t.blocked[oldKey] {
		delete(t.blocked, oldKey)
		t.blocked[foldName(newName)] = true
	}
	idxList := t.indexesByTable[oldKey]
	delete(t.indexesByTable, oldKey)
	t.indexesByTable[foldName(newName)] = idxList
	for _, idx := range idxList {
		oldIdxName := idx.Name
		oldIdxSQL := idx.SQL
		idx.Table = newName
		idx.TblName = newName
		if strings.HasPrefix(strings.ToLower(idx.Name), "sqlite_autoindex_") {
			n := autoIndexNumber(idx.Name)
			idx.Name = fmt.Sprintf("sqlite_autoindex_%s_%d", newName, n)
			idx.SQL = ""
		} else if idx.SQL != "" {
			idx.SQL = renameIndexTableSQL(idx.SQL, oldName, newName)
		}
		if err := t.updateSchemaRow(oldIdxName, "index", idx.Name, newName, idx.SQL); err != nil {
			return err
		}
		_ = oldIdxSQL
	}
	if !legacy {
		for _, v := range t.views {
			if !sqlHasIdentifier(v.SQL, oldName) && !sqlHasIdentifier(v.Text, oldName) {
				continue
			}
			newViewSQL := renameSQLIdentifier(v.SQL, oldName, newName)
			newText := renameSQLIdentifier(v.Text, oldName, newName)
			if err := t.updateSchemaRow(v.Name, "view", v.Name, v.Name, newViewSQL); err != nil {
				return err
			}
			v.SQL = newViewSQL
			v.Text = newText
		}
	}
	for _, tr := range t.triggersAll {
		if legacy {
			if foldName(tr.Table) != oldKey {
				continue
			}
			newTriggerSQL := renameIndexTableSQL(tr.SQL, oldName, newName)
			tr.Table = newName
			if err := t.updateSchemaRow(tr.Name, "trigger", tr.Name, tr.Table, newTriggerSQL); err != nil {
				return err
			}
			tr.SQL = newTriggerSQL
			continue
		}
		changed := foldName(tr.Table) == oldKey || sqlHasIdentifier(tr.SQL, oldName) || sqlHasIdentifier(tr.When, oldName)
		if !changed {
			for _, b := range tr.Body {
				if sqlHasIdentifier(b, oldName) {
					changed = true
					break
				}
			}
		}
		if !changed {
			continue
		}
		newTriggerSQL := renameSQLIdentifier(tr.SQL, oldName, newName)
		newWhen := renameSQLIdentifier(tr.When, oldName, newName)
		newBody := make([]string, len(tr.Body))
		for i, b := range tr.Body {
			newBody[i] = renameSQLIdentifier(b, oldName, newName)
		}
		if foldName(tr.Table) == oldKey {
			tr.Table = newName
		}
		if err := t.updateSchemaRow(tr.Name, "trigger", tr.Name, tr.Table, newTriggerSQL); err != nil {
			return err
		}
		tr.SQL = newTriggerSQL
		tr.When = newWhen
		tr.Body = newBody
	}
	if !legacy {
		for _, other := range t.tables {
			if other == tab {
				continue
			}
			changed := false
			for i := range other.ForeignKeys {
				if foldName(other.ForeignKeys[i].Table) == oldKey {
					other.ForeignKeys[i].Table = newName
					changed = true
				}
			}
			if changed {
				other.SQL = renameReferencesSQL(other.SQL, oldName, newName)
				if err := t.updateSchemaRow(other.Name, "table", other.Name, other.Name, other.SQL); err != nil {
					return err
				}
			}
		}
	}
	if seq := t.tables[foldName("sqlite_sequence")]; seq != nil {
		var ids []int64
		_ = t.w.scanTable(seq, func(id int64, vals []Value) error {
			if len(vals) > 0 && vals[0].Text(EncUTF8) == tab.Name && vals[0].Text(EncUTF8) == newName {
				return nil
			}
			if len(vals) > 0 && vals[0].Text(EncUTF8) == oldName {
				ids = append(ids, id)
			}
			return nil
		})
		for _, id := range ids {
			vals, ok, err := t.w.getRow(seq, id)
			if err != nil {
				return err
			}
			if ok {
				vals[0] = Text(newName)
				if err := t.updateRow("sqlite_sequence", id, id, vals); err != nil {
					return err
				}
			}
		}
	}
	t.w.hdr.SchemaCookie++
	return nil
}

func (t *Tx) updateSchemaRow(oldName, typ, newName, tblName, newSQL string) error {
	schema := &Table{RowidAlias: -1, ColumnsOK: true}
	schema.RootPage = 1
	var rowid int64
	var vals []Value
	if err := t.w.scanTable(schema, func(id int64, v []Value) error {
		if len(v) >= 5 && v[0].Text(EncUTF8) == typ && v[1].Text(EncUTF8) == oldName {
			rowid = id
			vals = append([]Value(nil), v...)
		}
		return nil
	}); err != nil {
		return err
	}
	if vals == nil {
		return fmt.Errorf("%w: schema row %s", ErrNoRow, oldName)
	}
	vals[1] = Text(newName)
	vals[2] = Text(tblName)
	if newSQL != "" || typ == "table" {
		vals[4] = Text(newSQL)
	}
	rec := encodeRecord(vals)
	cell, err := t.w.buildLeafCell(rowid, rec)
	if err != nil {
		return err
	}
	if err := t.w.deleteRow(1, rowid, schema); err != nil {
		return err
	}
	return t.w.insertTable(1, rowid, cell)
}

func renameCreateTableSQL(sql, oldName, newName string) string {
	i := skipSpace(sql, 0)
	if hasWordAt(sql, i, "CREATE") {
		i = skipSpace(sql, i+6)
	}
	if hasWordAt(sql, i, "TABLE") {
		i = skipSpace(sql, i+5)
	}
	if hasWordAt(sql, i, "IF") {
		i = skipSpace(sql, i+2)
		if hasWordAt(sql, i, "NOT") {
			i = skipSpace(sql, i+3)
		}
		if hasWordAt(sql, i, "EXISTS") {
			i = skipSpace(sql, i+6)
		}
	}
	_, end, err := scanName(sql, i)
	if err != nil {
		return sql
	}
	return sql[:i] + quoteIdent(newName) + sql[end:]
}

func renameReferencesSQL(sql, oldName, newName string) string {
	lower := strings.ToLower(sql)
	start := 0
	for {
		p := strings.Index(lower[start:], "references")
		if p < 0 {
			return sql
		}
		p += start
		i := skipSpace(sql, p+len("references"))
		name, end, err := scanName(sql, i)
		if err != nil {
			return sql
		}
		if strings.EqualFold(name, oldName) {
			sql = sql[:i] + quoteIdent(newName) + sql[end:]
			lower = strings.ToLower(sql)
		}
		start = i + 1
	}
}

func renameIndexTableSQL(sql, oldName, newName string) string {
	lower := strings.ToLower(sql)
	pos := strings.Index(lower, " on ")
	if pos < 0 {
		return sql
	}
	i := skipSpace(sql, pos+4)
	_, end, err := scanName(sql, i)
	if err != nil {
		return sql
	}
	return sql[:i] + quoteIdent(newName) + sql[end:]
}

func isAlterRename(sql string) bool {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "ALTER") {
		return false
	}
	i = skipSpace(sql, i+5)
	if !hasWordAt(sql, i, "TABLE") {
		return false
	}
	i = skipSpace(sql, i+5)
	_, i, err := scanName(sql, i)
	if err != nil {
		return false
	}
	return hasWordAt(sql, skipSpace(sql, i), "RENAME")
}

func parseAlterRenameColumn(sql string) (table, oldName, newName string, err error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "ALTER") {
		return "", "", "", fmt.Errorf("%w: expected ALTER", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	if !hasWordAt(sql, i, "TABLE") {
		return "", "", "", fmt.Errorf("%w: expected TABLE", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	table, i, err = scanName(sql, i)
	if err != nil {
		return "", "", "", err
	}
	i = skipSpace(sql, i)
	if !hasWordAt(sql, i, "RENAME") {
		return "", "", "", fmt.Errorf("%w: expected RENAME", ErrSyntax)
	}
	i = skipSpace(sql, i+6)
	if hasWordAt(sql, i, "COLUMN") {
		i = skipSpace(sql, i+6)
	}
	oldName, i, err = scanName(sql, i)
	if err != nil {
		return "", "", "", err
	}
	i = skipSpace(sql, i)
	if !hasWordAt(sql, i, "TO") {
		return "", "", "", fmt.Errorf("%w: expected TO", ErrSyntax)
	}
	i = skipSpace(sql, i+2)
	newName, i, err = scanName(sql, i)
	if err != nil {
		return "", "", "", err
	}
	return table, oldName, newName, nil
}

func isAlterRenameColumn(sql string) bool {
	_, _, _, err := parseAlterRenameColumn(sql)
	return err == nil
}

func (db *DB) AlterTableRenameColumn(sql string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.AlterTableRenameColumn(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) AlterTableRenameColumn(sql string) error {
	table, oldName, newName, err := parseAlterRenameColumn(sql)
	if err != nil {
		return err
	}
	tab := t.tables[foldName(table)]
	if tab == nil {
		return fmt.Errorf("%w: %s", ErrNoTable, table)
	}
	ci := columnIndex(tab, oldName)
	if ci < 0 {
		return fmt.Errorf("%w: %s", ErrNoTable, oldName)
	}
	if columnIndex(tab, newName) >= 0 {
		return fmt.Errorf("%w: duplicate column %s", ErrConstraint, newName)
	}
	for _, other := range t.tables {
		for _, fk := range other.ForeignKeys {
			if other == tab {
				continue
			}
			if foldName(fk.Table) == foldName(table) {
				for _, c := range fk.Columns {
					if strings.EqualFold(c, oldName) {
						return fmt.Errorf("%w: foreign key depends on %s.%s", ErrUnsupported, table, oldName)
					}
				}
			}
		}
	}
	newSQL := renameSQLIdentifierTail(tab.SQL, oldName, newName)
	if err := t.updateSchemaRow(tab.Name, "table", tab.Name, tab.Name, newSQL); err != nil {
		return err
	}
	tab.Columns[ci].Name = newName
	tab.SQL = newSQL
	for i := range tab.PKOrder {
		if strings.EqualFold(tab.PKOrder[i], oldName) {
			tab.PKOrder[i] = newName
		}
	}
	for i := range tab.UniqueSets {
		for j := range tab.UniqueSets[i] {
			if strings.EqualFold(tab.UniqueSets[i][j], oldName) {
				tab.UniqueSets[i][j] = newName
			}
		}
	}
	for i := range tab.Checks {
		tab.Checks[i] = renameSQLIdentifier(tab.Checks[i], oldName, newName)
	}
	for i := range tab.ForeignKeys {
		for j := range tab.ForeignKeys[i].ChildColumns {
			if strings.EqualFold(tab.ForeignKeys[i].ChildColumns[j], oldName) {
				tab.ForeignKeys[i].ChildColumns[j] = newName
			}
		}
	}
	for _, idx := range t.indexesByTable[foldName(tab.Name)] {
		oldIdxSQL := idx.SQL
		for i := range idx.Columns {
			if strings.EqualFold(idx.Columns[i], oldName) {
				idx.Columns[i] = newName
			}
		}
		for i := range idx.Exprs {
			idx.Exprs[i] = renameSQLIdentifier(idx.Exprs[i], oldName, newName)
		}
		if idx.SQL != "" {
			idx.SQL = renameSQLIdentifierTail(idx.SQL, oldName, newName)
		}
		if err := t.updateSchemaRow(idx.Name, "index", idx.Name, idx.Table, idx.SQL); err != nil {
			return err
		}
		_ = oldIdxSQL
	}
	for _, v := range t.views {
		if !sqlHasIdentifier(v.SQL, oldName) && !sqlHasIdentifier(v.Text, oldName) {
			continue
		}
		newSQL := renameSQLIdentifier(v.SQL, oldName, newName)
		newText := renameSQLIdentifier(v.Text, oldName, newName)
		if err := t.updateSchemaRow(v.Name, "view", v.Name, v.Name, newSQL); err != nil {
			return err
		}
		v.SQL = newSQL
		v.Text = newText
	}
	for _, tr := range t.triggersAll {
		if !sqlHasIdentifier(tr.SQL, oldName) && !sqlHasIdentifier(tr.When, oldName) {
			changed := false
			for _, b := range tr.Body {
				if sqlHasIdentifier(b, oldName) {
					changed = true
					break
				}
			}
			if !changed {
				continue
			}
		}
		newSQL := renameSQLIdentifier(tr.SQL, oldName, newName)
		newWhen := renameSQLIdentifier(tr.When, oldName, newName)
		newBody := make([]string, len(tr.Body))
		for i, b := range tr.Body {
			newBody[i] = renameSQLIdentifier(b, oldName, newName)
		}
		for i := range tr.OfColumns {
			if strings.EqualFold(tr.OfColumns[i], oldName) {
				tr.OfColumns[i] = newName
			}
		}
		if err := t.updateSchemaRow(tr.Name, "trigger", tr.Name, tr.Table, newSQL); err != nil {
			return err
		}
		tr.SQL = newSQL
		tr.When = newWhen
		tr.Body = newBody
	}
	t.w.hdr.SchemaCookie++
	return nil
}

func renameSQLIdentifierTail(sql, old, new string) string {
	start := strings.IndexByte(sql, '(')
	end := strings.LastIndexByte(sql, ')')
	if start < 0 || end <= start {
		return renameSQLIdentifier(sql, old, new)
	}
	return sql[:start] + "(" + renameSQLIdentifier(sql[start+1:end], old, new) + ")" + sql[end+1:]
}

func renameSQLIdentifier(s, old, new string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c == '\'' || c == '"' || c == '`' || c == '[' {
			q := c
			close := q
			if q == '[' {
				close = ']'
			}
			j := i + 1
			for j < len(s) {
				if s[j] == close {
					if q != '[' && j+1 < len(s) && s[j+1] == close {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			body := s[i+1 : j-1]
			if q != '[' {
				body = strings.ReplaceAll(body, string(close)+string(close), string(close))
			}
			if q != '\'' && strings.EqualFold(body, old) {
				b.WriteString(quoteIdent(new))
			} else {
				b.WriteString(s[i:j])
			}
			i = j
			continue
		}
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80 {
			j := i + 1
			for j < len(s) && (s[j] == '_' || s[j] >= '0' && s[j] <= '9' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 0x80) {
				j++
			}
			word := s[i:j]
			if strings.EqualFold(word, old) {
				b.WriteString(quoteIdent(new))
			} else {
				b.WriteString(word)
			}
			i = j
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func sqlHasIdentifier(sql, name string) bool {
	return renameSQLIdentifier(sql, name, "\x00") != sql
}

func parseAlterDropColumn(sql string) (table, name string, err error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "ALTER") {
		return "", "", fmt.Errorf("%w: expected ALTER", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	if !hasWordAt(sql, i, "TABLE") {
		return "", "", fmt.Errorf("%w: expected TABLE", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	table, i, err = scanName(sql, i)
	if err != nil {
		return "", "", err
	}
	i = skipSpace(sql, i)
	if !hasWordAt(sql, i, "DROP") {
		return "", "", fmt.Errorf("%w: expected DROP", ErrSyntax)
	}
	i = skipSpace(sql, i+4)
	if hasWordAt(sql, i, "COLUMN") {
		i = skipSpace(sql, i+6)
	}
	name, i, err = scanName(sql, i)
	if err != nil {
		return "", "", err
	}
	return table, name, nil
}

func isAlterDropColumn(sql string) bool {
	_, _, err := parseAlterDropColumn(sql)
	return err == nil
}

func (db *DB) AlterTableDropColumn(sql string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.AlterTableDropColumn(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) AlterTableDropColumn(sql string) error {
	table, name, err := parseAlterDropColumn(sql)
	if err != nil {
		return err
	}
	tab := t.tables[foldName(table)]
	if tab == nil {
		return fmt.Errorf("%w: %s", ErrNoTable, table)
	}
	ci := columnIndex(tab, name)
	if ci < 0 {
		return fmt.Errorf("%w: %s", ErrNoTable, name)
	}
	if ci == tab.RowidAlias || len(tab.Columns) == 1 {
		return fmt.Errorf("%w: cannot drop %s", ErrUnsupported, name)
	}
	for _, c := range tab.PKOrder {
		if strings.EqualFold(c, name) {
			return fmt.Errorf("%w: primary key column %s", ErrUnsupported, name)
		}
	}
	for _, set := range tab.UniqueSets {
		for _, c := range set {
			if strings.EqualFold(c, name) {
				return fmt.Errorf("%w: unique column %s", ErrUnsupported, name)
			}
		}
	}
	ownCheck := tab.Columns[ci].Check
	for _, c := range tab.Checks {
		if ownCheck != "" && c == ownCheck {
			continue
		}
		if sqlHasIdentifier(c, name) {
			return fmt.Errorf("%w: check uses %s", ErrUnsupported, name)
		}
	}
	for i := range tab.Columns {
		if tab.Columns[i].Generated != "" && sqlHasIdentifier(tab.Columns[i].Generated, name) {
			return fmt.Errorf("%w: generated column uses %s", ErrUnsupported, name)
		}
	}
	for _, idx := range t.indexesByTable[foldName(tab.Name)] {
		for _, c := range idx.Columns {
			if strings.EqualFold(c, name) {
				return fmt.Errorf("%w: index uses %s", ErrUnsupported, name)
			}
		}
		for _, e := range idx.Exprs {
			if sqlHasIdentifier(e, name) {
				return fmt.Errorf("%w: index uses %s", ErrUnsupported, name)
			}
		}
	}
	inlineFK := tab.Columns[ci].References
	for i := range tab.ForeignKeys {
		uses := false
		for _, c := range tab.ForeignKeys[i].ChildColumns {
			if strings.EqualFold(c, name) {
				uses = true
				break
			}
		}
		if uses && !(inlineFK != nil && len(tab.ForeignKeys[i].ChildColumns) == 1 && sameForeignKey(*inlineFK, tab.ForeignKeys[i])) {
			return fmt.Errorf("%w: foreign key uses %s", ErrUnsupported, name)
		}
	}
	for _, v := range t.views {
		if sqlHasIdentifier(v.SQL, name) || sqlHasIdentifier(v.Text, name) {
			return fmt.Errorf("%w: view uses %s", ErrUnsupported, name)
		}
	}
	for _, tr := range t.triggersAll {
		uses := foldName(tr.Table) == foldName(tab.Name) && sqlHasIdentifier(tr.SQL, name)
		if !uses {
			uses = sqlHasIdentifier(tr.When, name)
		}
		if !uses {
			for _, b := range tr.Body {
				if sqlHasIdentifier(b, name) {
					uses = true
					break
				}
			}
		}
		if uses {
			return fmt.Errorf("%w: trigger uses %s", ErrUnsupported, name)
		}
	}
	for _, other := range t.tables {
		for _, fk := range other.ForeignKeys {
			if foldName(fk.Table) == foldName(tab.Name) {
				for _, c := range fk.Columns {
					if strings.EqualFold(c, name) {
						return fmt.Errorf("%w: foreign key uses %s", ErrUnsupported, name)
					}
				}
			}
		}
	}
	var rows []struct {
		id   int64
		vals []Value
	}
	if err := t.w.scanTable(tab, func(id int64, vals []Value) error {
		rows = append(rows, struct {
			id   int64
			vals []Value
		}{id, append([]Value(nil), vals...)})
		return nil
	}); err != nil {
		return err
	}
	newTab := *tab
	newTab.Columns = append(append([]Column(nil), tab.Columns[:ci]...), tab.Columns[ci+1:]...)
	if inlineFK != nil {
		var kept []ForeignKey
		for _, fk := range newTab.ForeignKeys {
			if len(fk.ChildColumns) == 1 && strings.EqualFold(fk.ChildColumns[0], name) && sameForeignKey(*inlineFK, fk) {
				continue
			}
			kept = append(kept, fk)
		}
		newTab.ForeignKeys = kept
	}
	if ownCheck != "" {
		var kept []string
		for _, c := range newTab.Checks {
			if c != ownCheck {
				kept = append(kept, c)
			}
		}
		newTab.Checks = kept
	}
	if tab.RowidAlias > ci {
		newTab.RowidAlias--
	}
	newTab.SQL = removeColumnSQL(tab.SQL, name)
	newSQL := newTab.SQL
	newTab.checkExprs = nil
	newTab.genExprs = nil
	newTab.prepareExprs()
	key := foldName(tab.Name)
	t.tables[key] = &newTab
	for _, row := range rows {
		nv := append(append([]Value(nil), row.vals[:ci]...), row.vals[ci+1:]...)
		if err := t.updateRow(newTab.Name, row.id, row.id, nv); err != nil {
			t.tables[key] = tab
			return err
		}
	}
	if err := t.updateSchemaRow(tab.Name, "table", tab.Name, tab.Name, newSQL); err != nil {
		t.tables[key] = tab
		return err
	}
	t.w.hdr.SchemaCookie++
	return nil
}

func removeColumnSQL(sql, name string) string {
	start := strings.IndexByte(sql, '(')
	end := strings.LastIndexByte(sql, ')')
	if start < 0 || end <= start {
		return sql
	}
	body := sql[start+1 : end]
	items := splitTopLevel(body)
	kept := items[:0]
	for _, item := range items {
		trim := strings.TrimSpace(item)
		n, _, err := scanName(trim, 0)
		if err == nil && strings.EqualFold(n, name) {
			continue
		}
		kept = append(kept, item)
	}
	return sql[:start+1] + strings.Join(kept, ",") + sql[end:]
}

func sameForeignKey(a, b ForeignKey) bool {
	if !strings.EqualFold(a.Table, b.Table) || len(a.Columns) != len(b.Columns) {
		return false
	}
	for i := range a.Columns {
		if !strings.EqualFold(a.Columns[i], b.Columns[i]) {
			return false
		}
	}
	return strings.EqualFold(a.OnDelete, b.OnDelete) && strings.EqualFold(a.OnUpdate, b.OnUpdate)
}
