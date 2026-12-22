package sqlite

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// Trigger is one row from sqlite_schema with type trigger.
type Trigger struct {
	Entry
	Table     string
	Timing    string // BEFORE or AFTER
	Event     string // INSERT, UPDATE or DELETE
	OfColumns []string
	When      string
	Body      []string
	Supported bool
	// IfNotExists makes CREATE TRIGGER accept an existing name.
	IfNotExists bool
}

// Triggers returns the triggers in schema order.
func (db *DB) Triggers() ([]*Trigger, error) {
	lease1, err := db.readLock()
	if err != nil {
		return nil, err
	}
	defer db.readUnlock(lease1)
	return db.triggers()
}

func (db *DB) triggers() ([]*Trigger, error) {
	entries, err := db.entries()
	if err != nil {
		return nil, err
	}
	var out []*Trigger
	for _, e := range entries {
		if e.Type != "trigger" {
			continue
		}
		tr := &Trigger{Entry: e, Table: e.TblName}
		if e.SQL != "" {
			if p, err := parseCreateTrigger(e.SQL); err == nil {
				tr.Table = p.Table
				tr.Timing = p.Timing
				tr.Event = p.Event
				tr.OfColumns = p.OfColumns
				tr.When = p.When
				tr.Body = p.Body
				tr.Supported = true
			}
		}
		out = append(out, tr)
	}
	return out, nil
}

func parseCreateTrigger(sql string) (*Trigger, error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "CREATE") {
		return nil, fmt.Errorf("%w: expected CREATE", ErrSyntax)
	}
	i = skipSpace(sql, i+6)
	if !hasWordAt(sql, i, "TRIGGER") {
		return nil, fmt.Errorf("%w: expected TRIGGER", ErrSyntax)
	}
	i = skipSpace(sql, i+7)
	ifNotExists := false
	if hasWordAt(sql, i, "IF") {
		i = skipSpace(sql, i+2)
		if !hasWordAt(sql, i, "NOT") {
			return nil, fmt.Errorf("%w: expected NOT", ErrSyntax)
		}
		i = skipSpace(sql, i+3)
		if !hasWordAt(sql, i, "EXISTS") {
			return nil, fmt.Errorf("%w: expected EXISTS", ErrSyntax)
		}
		ifNotExists = true
		i = skipSpace(sql, i+6)
	}
	name, i, err := scanName(sql, i)
	if err != nil {
		return nil, err
	}
	i = skipSpace(sql, i)
	timing := "BEFORE"
	if hasWordAt(sql, i, "BEFORE") {
		i = skipSpace(sql, i+6)
	} else if hasWordAt(sql, i, "AFTER") {
		timing = "AFTER"
		i = skipSpace(sql, i+5)
	} else if hasWordAt(sql, i, "INSTEAD") {
		timing = "INSTEAD OF"
		i = skipSpace(sql, i+7)
		if !hasWordAt(sql, i, "OF") {
			return nil, fmt.Errorf("%w: expected OF", ErrSyntax)
		}
		i = skipSpace(sql, i+2)
	}
	event := ""
	if hasWordAt(sql, i, "INSERT") {
		event = "INSERT"
		i = skipSpace(sql, i+6)
	} else if hasWordAt(sql, i, "UPDATE") {
		event = "UPDATE"
		i = skipSpace(sql, i+6)
	} else if hasWordAt(sql, i, "DELETE") {
		event = "DELETE"
		i = skipSpace(sql, i+6)
	} else {
		return nil, fmt.Errorf("%w: trigger event", ErrSyntax)
	}
	var of []string
	if event == "UPDATE" && hasWordAt(sql, i, "OF") {
		i = skipSpace(sql, i+2)
		for {
			n, next, e := scanName(sql, i)
			if e != nil {
				return nil, e
			}
			of = append(of, n)
			i = skipSpace(sql, next)
			if i < len(sql) && sql[i] == ',' {
				i = skipSpace(sql, i+1)
				continue
			}
			break
		}
	}
	if !hasWordAt(sql, i, "ON") {
		return nil, fmt.Errorf("%w: expected ON", ErrSyntax)
	}
	i = skipSpace(sql, i+2)
	table, i, err := scanName(sql, i)
	if err != nil {
		return nil, err
	}
	i = skipSpace(sql, i)
	if hasWordAt(sql, i, "FOR") {
		i = skipSpace(sql, i+3)
		if !hasWordAt(sql, i, "EACH") {
			return nil, fmt.Errorf("%w: expected EACH", ErrSyntax)
		}
		i = skipSpace(sql, i+4)
		if !hasWordAt(sql, i, "ROW") {
			return nil, fmt.Errorf("%w: expected ROW", ErrSyntax)
		}
		i = skipSpace(sql, i+3)
	}
	when := ""
	if hasWordAt(sql, i, "WHEN") {
		i = skipSpace(sql, i+4)
		b := findWordOutside(sql, i, "BEGIN")
		if b < 0 {
			return nil, fmt.Errorf("%w: trigger body has no BEGIN", ErrSyntax)
		}
		when = strings.TrimSpace(sql[i:b])
		i = b
	}
	if !hasWordAt(sql, i, "BEGIN") {
		return nil, fmt.Errorf("%w: expected BEGIN", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	end := findLastWordOutside(sql, i, "END")
	if end < 0 {
		return nil, fmt.Errorf("%w: trigger body has no END", ErrSyntax)
	}
	bodyText := sql[i:end]
	body := splitStatements(bodyText)
	for _, stmt := range body {
		up := strings.ToUpper(strings.TrimSpace(stmt))
		if !(strings.HasPrefix(up, "INSERT") || strings.HasPrefix(up, "UPDATE") || strings.HasPrefix(up, "DELETE") ||
			strings.HasPrefix(up, "SELECT") || strings.HasPrefix(up, "WITH") || strings.HasPrefix(up, "RAISE")) {
			return nil, fmt.Errorf("%w: trigger body statement", ErrUnsupported)
		}
	}
	rest := strings.TrimSpace(sql[end+3:])
	if rest != "" && rest != ";" {
		return nil, fmt.Errorf("%w: text after trigger END", ErrSyntax)
	}
	tr := &Trigger{
		Entry:       Entry{Type: "trigger", Name: name, TblName: table, SQL: sql},
		Table:       table,
		Timing:      timing,
		Event:       event,
		OfColumns:   of,
		When:        when,
		Body:        body,
		Supported:   true,
		IfNotExists: ifNotExists,
	}
	return tr, nil
}

// findWordOutside returns the offset of word at or after start, skipping
// strings, quoted names and comments.
func findWordOutside(sql string, start int, word string) int {
	for i := start; i < len(sql); i++ {
		switch sql[i] {
		case '\'', '"', '`':
			q := sql[i]
			i++
			for i < len(sql) {
				if sql[i] == q {
					if i+1 < len(sql) && sql[i+1] == q {
						i += 2
						continue
					}
					break
				}
				i++
			}
		case '[':
			for i < len(sql) && sql[i] != ']' {
				i++
			}
		case '-':
			if i+1 < len(sql) && sql[i+1] == '-' {
				for i < len(sql) && sql[i] != '\n' {
					i++
				}
			}
		case '/':
			if i+1 < len(sql) && sql[i+1] == '*' {
				i += 2
				for i+1 < len(sql) && !(sql[i] == '*' && sql[i+1] == '/') {
					i++
				}
				i++
			}
		default:
			if hasWordAt(sql, i, word) {
				return i
			}
		}
	}
	return -1
}

func findLastWordOutside(sql string, start int, word string) int {
	last := -1
	for {
		i := findWordOutside(sql, start, word)
		if i < 0 {
			return last
		}
		last = i
		start = i + len(word)
	}
}

func (db *DB) CreateTrigger(sql string) (*Trigger, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	tr, err := tx.CreateTrigger(sql)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return tr, nil
}

// CreateTrigger executes CREATE TRIGGER for a BEFORE or AFTER row trigger
// whose body contains INSERT, UPDATE or DELETE statements.
func (t *Tx) CreateTrigger(sql string) (*Trigger, error) {
	if t.done {
		return nil, ErrDone
	}
	tr, err := parseCreateTrigger(sql)
	if err != nil {
		return nil, err
	}
	var tab *Table
	if tr.Timing == "INSTEAD OF" {
		v := t.views[foldName(tr.Table)]
		if v == nil {
			return nil, fmt.Errorf("%w: INSTEAD OF target is not a view: %s", ErrNoTable, tr.Table)
		}
		if len(v.Columns) == 0 {
			names, err := t.deriveViewColumns(v)
			if err != nil {
				return nil, err
			}
			v.Columns = names
		}
		tab = viewAsTable(v)
	} else {
		var ok bool
		tab, ok = t.tables[foldName(tr.Table)]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrNoTable, tr.Table)
		}
	}
	for _, other := range t.triggersAll {
		if foldName(other.Name) == foldName(tr.Name) {
			if tr.IfNotExists {
				return other, nil
			}
			return nil, fmt.Errorf("%w: trigger %s already exists", ErrConstraint, tr.Name)
		}
	}
	for _, col := range tr.OfColumns {
		if columnIndex(tab, col) < 0 {
			return nil, fmt.Errorf("%w: no such column: %s", ErrNoTable, col)
		}
	}
	rec := encodeRecord([]Value{
		{Kind: KindText, Bytes: []byte("trigger")},
		{Kind: KindText, Bytes: []byte(tr.Name)},
		{Kind: KindText, Bytes: []byte(tr.Table)},
		{Kind: KindInt, Int: 0},
		{Kind: KindText, Bytes: []byte(sql)},
	})
	rowid, err := t.w.maxRowid(1)
	if err != nil {
		return nil, err
	}
	rowid++
	cell, err := t.w.buildLeafCell(rowid, rec)
	if err != nil {
		return nil, err
	}
	if err := t.w.insertTable(1, rowid, cell); err != nil {
		return nil, err
	}
	t.w.hdr.SchemaCookie++
	t.triggersAll = append(t.triggersAll, tr)
	t.triggersByTable[foldName(tab.Name)] = append(t.triggersByTable[foldName(tab.Name)], tr)
	return tr, nil
}

func (t *Tx) fireTriggers(timing, event string, tab *Table, old, new []Value, changed map[int]bool) error {
	list := t.triggersByTable[foldName(tab.Name)]
	if len(list) == 0 {
		return nil
	}
	for _, tr := range list {
		if !tr.Supported || tr.Timing != timing || tr.Event != event {
			continue
		}
		if event == "UPDATE" && len(tr.OfColumns) > 0 {
			match := false
			for _, name := range tr.OfColumns {
				ci := columnIndex(tab, name)
				if ci >= 0 && changed[ci] {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}
		key := foldName(tr.Name)
		if !t.recursiveTriggers && t.activeTriggers[key] {
			continue
		}
		if t.triggerDepth >= 64 {
			return fmt.Errorf("%w: triggers nested too deeply", ErrConstraint)
		}
		if tr.When != "" {
			ok, err := evalTriggerWhen(tr.When, tab, old, new)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
		}
		t.activeTriggers[key] = true
		t.triggerDepth++
		for _, stmt := range tr.Body {
			bound, err := substituteTriggerRefs(stmt, tab, old, new)
			if err != nil {
				delete(t.activeTriggers, key)
				t.triggerDepth--
				return err
			}
			if err := t.execTriggerStmt(bound); err != nil {
				delete(t.activeTriggers, key)
				t.triggerDepth--
				return err
			}
		}
		delete(t.activeTriggers, key)
		t.triggerDepth--
	}
	return nil
}

func evalTriggerWhen(expr string, tab *Table, old, new []Value) (bool, error) {
	bound, err := substituteTriggerRefs(expr, tab, old, new)
	if err != nil {
		return false, err
	}
	toks, err := lexSQL(bound)
	if err != nil {
		return false, err
	}
	p := &tokParser{toks: toks}
	e, err := p.orExpr()
	if err != nil {
		return false, err
	}
	if p.punct(";") {
		p.next()
	}
	if p.pos != len(p.toks) {
		return false, fmt.Errorf("%w: trailing tokens in WHEN", ErrSyntax)
	}
	v, err := e.eval(0, nil)
	if err != nil {
		return false, err
	}
	return truth(v), nil
}

func substituteTriggerRefs(sql string, tab *Table, old, new []Value) (string, error) {
	var b strings.Builder
	for i := 0; i < len(sql); {
		c := sql[i]
		if c == '\'' || c == '"' || c == '`' {
			q := c
			j := i + 1
			for j < len(sql) {
				if sql[j] == q {
					if j+1 < len(sql) && sql[j+1] == q {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '[' {
			j := i + 1
			for j < len(sql) && sql[j] != ']' {
				j++
			}
			if j < len(sql) {
				j++
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '-' && i+1 < len(sql) && sql[i+1] == '-' {
			j := i
			for j < len(sql) && sql[j] != '\n' {
				j++
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '/' && i+1 < len(sql) && sql[i+1] == '*' {
			j := i + 2
			for j+1 < len(sql) && !(sql[j] == '*' && sql[j+1] == '/') {
				j++
			}
			if j+1 < len(sql) {
				j += 2
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80 {
			j := i
			for j < len(sql) && (sql[j] == '_' || sql[j] == '$' || sql[j] >= '0' && sql[j] <= '9' || sql[j] >= 'A' && sql[j] <= 'Z' || sql[j] >= 'a' && sql[j] <= 'z' || sql[j] >= 0x80) {
				j++
			}
			word := sql[i:j]
			if strings.EqualFold(word, "OLD") || strings.EqualFold(word, "NEW") {
				k := skipSpace(sql, j)
				if k < len(sql) && sql[k] == '.' {
					k = skipSpace(sql, k+1)
					col, next, err := scanName(sql, k)
					if err != nil {
						return "", err
					}
					ci := columnIndex(tab, col)
					if ci < 0 && isRowidName(col) {
						ci = tab.RowidAlias
					}
					if ci < 0 {
						return "", fmt.Errorf("%w: no such column: %s", ErrNoTable, col)
					}
					vals := old
					if strings.EqualFold(word, "NEW") {
						vals = new
					}
					var v Value
					if isRowidName(col) {
						if tab.RowidAlias >= 0 && ci < len(vals) {
							v = vals[ci]
						}
					} else if ci < len(vals) {
						v = vals[ci]
					}
					b.WriteString(triggerLiteral(v))
					i = next
					continue
				}
			}
			b.WriteString(word)
			i = j
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), nil
}

func triggerLiteral(v Value) string {
	switch v.Kind {
	case KindNull:
		return "NULL"
	case KindInt:
		return strconv.FormatInt(v.Int, 10)
	case KindFloat:
		return formatRealText(v.Float)
	case KindText:
		return "'" + strings.ReplaceAll(string(v.Bytes), "'", "''") + "'"
	case KindBlob:
		return "X'" + hex.EncodeToString(v.Bytes) + "'"
	}
	return "NULL"
}

func triggerRow(tab *Table, rowid int64, vals []Value) []Value {
	out := make([]Value, len(tab.Columns))
	for i := range out {
		out[i] = Null()
	}
	copy(out, vals)
	if tab.RowidAlias >= 0 && tab.RowidAlias < len(out) {
		out[tab.RowidAlias] = Int(rowid)
	}
	return out
}

func changedColumns(tab *Table, old, new []Value) map[int]bool {
	out := make(map[int]bool)
	for i := range tab.Columns {
		var a, b Value
		if i < len(old) {
			a = old[i]
		}
		if i < len(new) {
			b = new[i]
		}
		if compareValues(a, b) != 0 || a.Kind != b.Kind {
			out[i] = true
		}
	}
	return out
}
