package sqlite

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// Dump writes the database as SQL text: CREATE statements and one INSERT per
// row, then the remaining schema objects. When only is non-empty, only those
// tables are dumped.
func (db *DB) Dump(w io.Writer, only []string) error {
	lease1, err := db.readLock()
	if err != nil {
		return err
	}
	defer db.readUnlock(lease1)
	return db.dump(w, only)
}

func (db *DB) dump(w io.Writer, only []string) error {
	entries, err := db.entries()
	if err != nil {
		return err
	}
	tables, err := db.tables()
	if err != nil {
		return err
	}
	sel := make(map[string]bool, len(only))
	for _, n := range only {
		sel[n] = true
	}
	want := func(name string) bool { return len(sel) == 0 || sel[name] }

	bw := bufio.NewWriterSize(w, 64*1024)
	if _, err := io.WriteString(bw, "BEGIN TRANSACTION;\n"); err != nil {
		return err
	}
	// An external content full text table can rebuild its index only after the
	// tables that hold its text are filled, so its command waits for the end.
	var rebuilds []string
	// The two internal tables cannot be created directly (SQLite rejects
	// "CREATE TABLE sqlite_sequence" and "CREATE TABLE sqlite_stat1"), so the
	// statements that own them recreate them: a table with AUTOINCREMENT makes
	// sqlite_sequence, and "ANALYZE sqlite_master" makes sqlite_stat1. Their rows
	// are therefore written after the schema.
	var deferred []*Table
	for _, t := range tables {
		if t.Name == "sqlite_master" || !want(t.Name) || t.Shadow {
			continue
		}
		switch t.Name {
		case "sqlite_sequence", "sqlite_stat1", "sqlite_stat4":
			// sqlite_stat4 has no counterpart here (no STAT4 planner), so its
			// statistics are dropped and can be recomputed with ANALYZE.
			if t.Name != "sqlite_stat4" {
				deferred = append(deferred, t)
			}
			continue
		}
		if t.SQL != "" {
			if _, err := fmt.Fprintf(bw, "%s;\n", strings.TrimSpace(t.SQL)); err != nil {
				return err
			}
		}
		if t.Virtual {
			// A module owns the rows of its virtual table. An fts table with
			// internal content keeps them in its <name>_content shadow table,
			// so replay them through the virtual table and let the module
			// rebuild its index; anything else can only be created empty.
			rebuild, err := db.dumpVirtualRows(bw, t, tables)
			if err != nil {
				return err
			}
			if rebuild {
				rebuilds = append(rebuilds, t.Name)
			}
			continue
		}
		if err := db.dumpRows(bw, t); err != nil {
			return err
		}
	}
	for _, name := range rebuilds {
		if _, err := fmt.Fprintf(bw, "INSERT INTO %s(%s) VALUES('rebuild');\n",
			quoteIdent(name), quoteIdent(name)); err != nil {
			return err
		}
	}
	for _, e := range entries {
		if e.Type == "table" || e.SQL == "" {
			continue
		}
		if strings.HasPrefix(e.Name, "sqlite_autoindex_") {
			continue
		}
		if _, err := fmt.Fprintf(bw, "%s;\n", strings.TrimSpace(e.SQL)); err != nil {
			return err
		}
	}
	for _, t := range deferred {
		switch t.Name {
		case "sqlite_sequence":
			if _, err := io.WriteString(bw, "DELETE FROM sqlite_sequence;\n"); err != nil {
				return err
			}
		case "sqlite_stat1":
			if _, err := io.WriteString(bw, "ANALYZE sqlite_master;\n"); err != nil {
				return err
			}
		}
		if err := db.dumpRows(bw, t); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(bw, "COMMIT;\n"); err != nil {
		return err
	}
	return bw.Flush()
}

func (db *DB) dumpRows(w io.Writer, t *Table) error {
	prefix := "INSERT INTO " + quoteIdent(t.Name) + " VALUES("
	// A table with a generated column has to name the columns it inserts, because an
	// INSERT without a list replays the values positionally over every declared column and
	// the generated ones have no stored value.
	if t.ColumnsOK && t.hasGenerated {
		names := make([]string, 0, len(t.Columns))
		for _, ci := range t.DumpColumns() {
			names = append(names, quoteIdent(t.Columns[ci].Name))
		}
		prefix = "INSERT INTO " + quoteIdent(t.Name) + "(" + strings.Join(names, ",") + ") VALUES("
	}
	var sb strings.Builder
	sb.Grow(256)
	// A record holds one value per RecordSlots entry; a VIRTUAL generated
	// column has no slot. An INSERT replays every column except the generated
	// ones, positionally, as the shell does. A record can hold fewer values
	// than the table has columns after ALTER TABLE ADD COLUMN, so the missing
	// trailing columns replay their declared default.
	slots := t.RecordSlots()
	want := t.DumpColumns()
	if !t.ColumnsOK {
		slots, want = nil, nil
	}
	err := db.scanTableStored(t, func(rowid int64, vals []Value, stored int) error {
		sb.Reset()
		sb.WriteString(prefix)
		if want == nil {
			// Without the column list the stored order is the best we have.
			for i := range vals {
				if i > 0 {
					sb.WriteByte(',')
				}
				db.writeLiteral(&sb, vals[i])
			}
			sb.WriteString(");\n")
			_, err := io.WriteString(w, sb.String())
			return err
		}
		slotOf := make(map[int]int, len(slots))
		for k, ci := range slots {
			slotOf[ci] = k
		}
		for n, ci := range want {
			if n > 0 {
				sb.WriteByte(',')
			}
			if k, ok := slotOf[ci]; ok && k < stored {
				v := vals[ci]
				if ci == t.RowidAlias && v.IsNull() {
					sb.WriteString(strconv.FormatInt(rowid, 10))
					continue
				}
				db.writeLiteral(&sb, v)
				continue
			}
			if d := t.Columns[ci].Default; d != "" {
				sb.WriteString(d)
			} else {
				sb.WriteString("NULL")
			}
		}
		sb.WriteString(");\n")
		_, err := io.WriteString(w, sb.String())
		return err
	})
	return err
}

// dumpVirtualRows replays the content of an fts virtual table through the
// table itself, which rebuilds the module's index. It reports whether the table
// instead needs a rebuild command once every table is filled.
func (db *DB) dumpVirtualRows(bw *bufio.Writer, t *Table, tables []*Table) (bool, error) {
	if !isFTSModule(t.SQL) {
		// An r-tree stores its rows in its shadow tables, which are skipped,
		// so replay the logical rows and let the module rebuild the tree.
		if isRTreeModule(t.SQL) {
			if cols, ok := virtualColumns(t.SQL); ok && len(cols) > 0 {
				// An r-tree insert takes the declared columns positionally.
				return false, dumpModuleRows(bw, db, t, cols, false, true)
			}
		}
		return false, nil
	}
	cols, ok := virtualColumns(t.SQL)
	if !ok || len(cols) == 0 {
		return false, nil
	}
	var content *Table
	lower := strings.ToLower(t.Name) + "_content"
	for _, cand := range tables {
		if strings.ToLower(cand.Name) == lower {
			content = cand
			break
		}
	}
	if content == nil {
		// An external content table reads its text from another table, so it
		// rebuilds after that table is filled; a contentless table has no text
		// to rebuild from.
		if hasContentOption(t.SQL) {
			return true, nil
		}
		if ftsContentlessSQL(t.SQL) {
			return false, nil
		}
		// This engine keeps a plain table's text in its own shadow rows, so
		// replay it through the table to rebuild the index.
		return false, dumpModuleRows(bw, db, t, cols, true, false)
	}

	names := make([]string, 0, len(cols)+1)
	names = append(names, quoteIdent("rowid"))
	for _, c := range cols {
		names = append(names, quoteIdent(c))
	}
	prefix := "INSERT INTO " + quoteIdent(t.Name) + "(" + strings.Join(names, ",") + ") VALUES("
	var sb strings.Builder
	sb.Grow(256)
	return false, db.scanTable(content, func(rowid int64, vals []Value) error {
		if len(vals) != len(cols)+1 {
			return nil
		}
		sb.Reset()
		sb.WriteString(prefix)
		sb.WriteString(strconv.FormatInt(rowid, 10))
		for _, v := range vals[1:] {
			sb.WriteByte(',')
			db.writeLiteral(&sb, v)
		}
		sb.WriteString(");\n")
		_, err := io.WriteString(bw, sb.String())
		return err
	})
}

// virtualColumns returns the column names of a CREATE VIRTUAL TABLE statement,
// which are its module arguments that are not name=value options.
func virtualColumns(sql string) ([]string, bool) {
	i := strings.Index(strings.ToUpper(sql), "USING")
	if i < 0 {
		return nil, false
	}
	rest := sql[i+len("USING"):]
	open := strings.IndexByte(rest, '(')
	if open < 0 {
		return nil, false
	}
	var args []string
	depth := 0
	start := open + 1
	inQuote := byte(0)
	for j := start; j < len(rest); j++ {
		c := rest[j]
		if inQuote != 0 {
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			inQuote = c
		case '(':
			depth++
		case ')':
			if depth == 0 {
				args = append(args, rest[start:j])
				goto parsed
			}
			depth--
		case ',':
			if depth == 0 {
				args = append(args, rest[start:j])
				start = j + 1
			}
		}
	}
	return nil, false
parsed:
	var cols []string
	for _, arg := range args {
		arg = strings.TrimSpace(arg)
		if arg == "" || strings.Contains(arg, "=") {
			continue
		}
		name := arg
		quoted := false
		if len(name) >= 2 {
			switch name[0] {
			case '"', '\'', '`':
				if name[len(name)-1] == name[0] {
					quoted = true
					q := string(name[0])
					name = strings.ReplaceAll(name[1:len(name)-1], q+q, q)
				}
			}
		}
		if name == "" {
			return nil, false
		}
		if !quoted {
			for _, r := range name {
				if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
					return nil, false
				}
			}
		}
		cols = append(cols, name)
	}
	return cols, true
}

// isModuleNameByte reports an identifier character that could continue a
// module name.
func isModuleNameByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// hasContentOption reports whether a CREATE VIRTUAL TABLE statement names an
// external content table, which is not the module argument content=”.
func hasContentOption(sql string) bool {
	u := strings.ToLower(sql)
	i := strings.Index(u, "content")
	for i >= 0 {
		rest := strings.TrimSpace(u[i+len("content"):])
		if strings.HasPrefix(rest, "=") {
			rest = strings.TrimSpace(rest[1:])
			return !strings.HasPrefix(rest, "''") && !strings.HasPrefix(rest, "\"\"")
		}
		next := strings.Index(u[i+1:], "content")
		if next < 0 {
			return false
		}
		i += 1 + next
	}
	return false
}

// isFTSModule reports whether a CREATE VIRTUAL TABLE statement names an fts3,
// fts4 or fts5 module, whose index can be rebuilt from its content.
func isFTSModule(sql string) bool {
	u := strings.ToUpper(sql)
	i := strings.Index(u, "USING")
	if i < 0 {
		return false
	}
	rest := strings.TrimSpace(u[i+len("USING"):])
	for _, m := range []string{"FTS3", "FTS4", "FTS5"} {
		if !strings.HasPrefix(rest, m) {
			continue
		}
		// The module name must end there: fts5vocab has no rebuild command.
		if len(rest) == len(m) || !isModuleNameByte(rest[len(m)]) {
			return true
		}
	}
	return false
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func (db *DB) writeLiteral(sb *strings.Builder, v Value) {
	switch v.Kind {
	case KindNull:
		sb.WriteString("NULL")
	case KindInt:
		sb.WriteString(strconv.FormatInt(v.Int, 10))
	case KindFloat:
		sb.WriteString(floatLiteral(v.Float))
	case KindBlob:
		sb.WriteString("X'")
		sb.WriteString(hex.EncodeToString(v.Bytes))
		sb.WriteByte('\'')
	case KindText:
		s := v.Text(db.hdr.Encoding)
		if strings.IndexByte(s, 0) >= 0 {
			// A SQL string literal cannot carry a NUL byte portably.
			sb.WriteString("CAST(X'")
			sb.WriteString(hex.EncodeToString([]byte(s)))
			sb.WriteString("' AS TEXT)")
			return
		}
		sb.WriteByte('\'')
		sb.WriteString(strings.ReplaceAll(s, "'", "''"))
		sb.WriteByte('\'')
	default:
		sb.WriteString("NULL")
	}
}

// floatLiteral writes a REAL so that it reads back as a REAL rather than an
// INTEGER under column affinity.
func floatLiteral(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NULL /* NaN */"
	case math.IsInf(f, 1):
		return "9e999"
	case math.IsInf(f, -1):
		return "-9e999"
	}
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	return s
}

// ftsContentlessSQL reports a full text table declared with content=”.
func ftsContentlessSQL(sql string) bool {
	u := strings.ToLower(sql)
	i := strings.Index(u, "content")
	for i >= 0 {
		rest := strings.TrimSpace(u[i+len("content"):])
		if strings.HasPrefix(rest, "=") {
			rest = strings.TrimSpace(rest[1:])
			return strings.HasPrefix(rest, "''") || strings.HasPrefix(rest, "\"\"")
		}
		next := strings.Index(u[i+1:], "content")
		if next < 0 {
			return false
		}
		i += 1 + next
	}
	return false
}

// dumpModuleRows replays the logical rows of a virtual table that stores them
// itself: a full text table with internal content, or an r-tree.
func dumpModuleRows(bw *bufio.Writer, db *DB, t *Table, cols []string, withRowid, positional bool) error {
	names := make([]string, 0, len(cols)+1)
	if withRowid {
		names = append(names, quoteIdent("rowid"))
	}
	for _, c := range cols {
		names = append(names, quoteIdent(c))
	}
	sel := strings.Join(names, ",")
	prefix := "INSERT INTO " + quoteIdent(t.Name) + "(" + sel + ") VALUES("
	if positional {
		prefix = "INSERT INTO " + quoteIdent(t.Name) + " VALUES("
	}
	r, err := db.query("SELECT " + sel + " FROM " + quoteIdent(t.Name))
	if err != nil {
		return err
	}
	defer r.Close()
	var sb strings.Builder
	sb.Grow(256)
	for r.Next() {
		vals := r.Values()
		sb.Reset()
		sb.WriteString(prefix)
		for i, v := range vals {
			if i > 0 {
				sb.WriteByte(',')
			}
			db.writeLiteral(&sb, v)
		}
		sb.WriteString(");\n")
		if _, err := io.WriteString(bw, sb.String()); err != nil {
			return err
		}
	}
	return r.Err()
}

// isRTreeModule reports whether a CREATE VIRTUAL TABLE statement names the
// rtree or rtree_i32 module.
func isRTreeModule(sql string) bool {
	u := strings.ToUpper(sql)
	i := strings.Index(u, "USING")
	if i < 0 {
		return false
	}
	rest := strings.TrimSpace(u[i+len("USING"):])
	for _, m := range []string{"RTREE_I32", "RTREE"} {
		if !strings.HasPrefix(rest, m) {
			continue
		}
		if len(rest) == len(m) || !isModuleNameByte(rest[len(m)]) {
			return true
		}
	}
	return false
}
