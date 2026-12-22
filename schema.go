package sqlite

import (
	"fmt"
	"io"
	"strings"
)

// Entry is one row of sqlite_master (the schema table rooted at page 1).
type Entry struct {
	Type     string // table, index, view, trigger
	Name     string
	TblName  string
	RootPage uint32
	SQL      string // empty when NULL, as for the autoindexes
}

// IsInternal reports an object that SQLite itself owns.
func (e Entry) IsInternal() bool {
	return e.Name == "sqlite_master" || strings.HasPrefix(e.Name, "sqlite_")
}

// Column is one column of a table, as recovered from the CREATE TABLE text.
type Column struct {
	Name          string
	Type          string
	NotNull       bool
	PK            bool
	PKDesc        bool
	Autoincrement bool
	Default       string
	Unique        bool
	// Check is the text inside a column level CHECK (...), empty when there is
	// none.
	Check string
	// Collate is the name of a column level COLLATE clause, empty when there is
	// none. The SQL layer validates the name because sqlfile does not know which
	// collations are implemented.
	Collate string
	// Conflict is the action of a column level ON CONFLICT clause, empty when
	// there is none.
	Conflict string
	// References is a column level REFERENCES clause, nil when there is none.
	References *ForeignKey
	// Generated is the expression of a GENERATED ALWAYS AS (...) column,
	// empty for an ordinary column.
	Generated string
	// Stored records the STORED keyword of a generated column. A VIRTUAL
	// column leaves it false.
	Stored bool
	// affinity caches affinityOfType(Type), which an insert reads per value, and
	// affinitySet marks it computed. It is filled when the table is prepared, never
	// lazily, because a loaded table is shared between statements and connections.
	affinity    affinity
	affinitySet bool
}

// ForeignKey is a parsed REFERENCES clause.
type ForeignKey struct {
	Table        string
	Columns      []string
	ChildColumns []string
	OnDelete     string
	OnUpdate     string
	// Deferrable records a DEFERRABLE keyword, and Deferred records an
	// INITIALLY DEFERRED clause.
	Deferrable bool
	Deferred   bool
}

// TableConstraint is a table level PRIMARY KEY, UNIQUE or CHECK clause.
type TableConstraint struct {
	Kind    string   // PRIMARY, UNIQUE or CHECK
	Columns []string // for PRIMARY and UNIQUE
	// Collations holds an explicit COLLATE for the matching column, empty when
	// the clause does not name one.
	Collations []string
	Check      string // for CHECK
	// Foreign holds a table level FOREIGN KEY clause.
	Foreign *ForeignKey
	// Conflict is the action of a table level ON CONFLICT clause.
	Conflict string
}

// IsRowidAlias reports the INTEGER PRIMARY KEY idiom, whose column value is
// stored as the rowid rather than in the record.
func (c Column) IsRowidAlias() bool {
	return c.PK && !c.PKDesc && strings.EqualFold(strings.TrimSpace(c.Type), "INTEGER")
}

// Table is a table schema entry with its parsed columns.
type Table struct {
	Entry
	Columns      []Column
	WithoutRowid bool
	Strict       bool
	// ColumnsOK is false when the CREATE TABLE text could not be parsed,
	// in which case Columns is empty and rows are still readable.
	ColumnsOK bool
	// RowidAlias is the index of the INTEGER PRIMARY KEY column, or -1.
	RowidAlias int
	// PKOrder lists the primary key columns of a WITHOUT ROWID table in key
	// order. Its records store those columns first, then the remaining columns
	// in declaration order.
	PKOrder []string
	// Checks lists CHECK expressions enforced on writes.
	Checks []string
	// checkExprs and genExprs hold the CHECK expressions and the generated
	// column expressions parsed and resolved once, so a write or a scan does
	// not parse SQL for every row. They are nil when a table was built without
	// them, and the callers then parse as a fallback.
	checkExprs []qexpr
	genExprs   []qexpr
	// slots and dumpCols cache RecordSlots and DumpColumns, so a scan does not
	// allocate them per row.
	slots    []int
	dumpCols []int
	// The write path walks the columns of every row, so the decisions a row needs
	// are precomputed: the affinity to apply, whether a column is generated, the
	// NOT NULL columns, the strict type each column accepts (0 when the table is not
	// strict) and whether the table has generated columns at all.
	affinities   []affinity
	genCols      []bool
	notNullCols  []int
	strictKinds  []strictKind
	hasGenerated bool
	// UniqueSets lists UNIQUE constraints in declaration order.
	UniqueSets [][]string
	// ForeignKeys lists REFERENCES clauses for PRAGMA foreign_key_list.
	ForeignKeys []ForeignKey
	// Autoincrement marks an INTEGER PRIMARY KEY AUTOINCREMENT table.
	Autoincrement bool
	// Virtual marks a CREATE VIRTUAL TABLE, and Shadow a table that a module
	// creates beside its virtual table (an fts5 t_data, t_idx and so on).
	Virtual    bool
	Shadow     bool
	Module     string
	ModuleArgs string
}

// prepareExprs parses and resolves the CHECK and generated column expressions
// once per table. A text that does not parse leaves the cache nil, and the
// callers keep their per-row fallback so the error surfaces where it did.
func (t *Table) prepareExprs() {
	if len(t.Checks) > 0 {
		exprs := make([]qexpr, 0, len(t.Checks))
		ok := true
		for _, text := range t.Checks {
			e, err := parseExprText(text)
			if err == nil {
				err = resolveExpr(e, t)
			}
			if err != nil {
				ok = false
				break
			}
			exprs = append(exprs, e)
		}
		if ok {
			t.checkExprs = exprs
		}
	}
	// The column affinities are fixed for the life of the table too, and an insert
	// reads them per value.
	t.affinities = append(t.affinities[:0], make([]affinity, len(t.Columns))...)
	t.genCols = append(t.genCols[:0], make([]bool, len(t.Columns))...)
	t.notNullCols = t.notNullCols[:0]
	t.strictKinds = append(t.strictKinds[:0], make([]strictKind, len(t.Columns))...)
	t.hasGenerated = false
	for i := range t.Columns {
		c := &t.Columns[i]
		c.affinity = affinityOfType(c.Type)
		c.affinitySet = true
		t.affinities[i] = c.affinity
		if c.Generated != "" {
			t.genCols[i] = true
			t.hasGenerated = true
		}
		if c.NotNull && i != t.RowidAlias {
			t.notNullCols = append(t.notNullCols, i)
		}
		if t.Strict {
			t.strictKinds[i] = strictKindOf(c.Type)
		}
	}
	// The slot lists are fixed for the life of the table.
	t.slots = t.slots[:0]
	t.dumpCols = t.dumpCols[:0]
	for i, c := range t.Columns {
		if c.Generated != "" && !c.Stored {
			continue
		}
		t.slots = append(t.slots, i)
		if c.Generated == "" {
			t.dumpCols = append(t.dumpCols, i)
		}
	}
	if !t.hasGenerated {
		return
	}
	exprs := make([]qexpr, len(t.Columns))
	for i, c := range t.Columns {
		if c.Generated == "" {
			continue
		}
		e, err := parseExprText(c.Generated)
		if err == nil {
			err = resolveExpr(e, t)
		}
		if err != nil {
			return
		}
		exprs[i] = e
	}
	t.genExprs = exprs
}

// Entries returns the sqlite_master rows in schema order.
func (db *DB) Entries() ([]Entry, error) {
	lease1, err := db.readLock()
	if err != nil {
		return nil, err
	}
	defer db.readUnlock(lease1)
	return db.entries()
}

func (db *DB) entries() ([]Entry, error) {
	if out, ok := db.cachedEntries(); ok {
		return out, nil
	}
	if db.filePages == 0 {
		// A database that was created but never written has no schema page.
		return nil, nil
	}
	cur, err := db.NewTableCursor(1)
	if err != nil {
		return nil, err
	}
	enc := db.hdr.Encoding
	var out []Entry
	for {
		_, payload, err := cur.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		vals, err := DecodeRecord(payload)
		if err != nil {
			return nil, fmt.Errorf("schema row: %w", err)
		}
		if len(vals) < 5 {
			return nil, corruptf("schema row has %d columns, want 5", len(vals))
		}
		e := Entry{
			Type:    vals[0].Text(enc),
			Name:    vals[1].Text(enc),
			TblName: vals[2].Text(enc),
		}
		if vals[3].Kind == KindInt {
			e.RootPage = uint32(vals[3].Int)
		}
		if vals[4].Kind == KindText {
			e.SQL = vals[4].Text(enc)
		}
		out = append(out, e)
	}
}

// Tables returns the table objects with parsed columns.
func (db *DB) Tables() ([]*Table, error) {
	lease2, err := db.readLock()
	if err != nil {
		return nil, err
	}
	defer db.readUnlock(lease2)
	return db.tables()
}

func (db *DB) tables() ([]*Table, error) {
	if out, ok := db.cachedTables(); ok {
		return out, nil
	}
	entries, err := db.entries()
	if err != nil {
		return nil, err
	}
	var out []*Table
	for _, e := range entries {
		if e.Type != "table" {
			continue
		}
		t := &Table{Entry: e, RowidAlias: -1}
		if _, module, args, ok := parseCreateVirtualSQL(e.SQL); ok {
			// A virtual table's columns come from its module, not from a
			// CREATE TABLE list.
			t.Virtual = true
			t.Module = module
			t.ModuleArgs = args
			if cols := virtualTableColumns(module, args); len(cols) > 0 {
				t.Columns = cols
				t.ColumnsOK = true
			}
			t.prepareExprs()
			out = append(out, t)
			continue
		}
		if e.SQL != "" {
			cols, cons, wr, strict, perr := ParseCreateTableFull(e.SQL)
			if perr == nil {
				t.Columns = cols
				t.WithoutRowid = wr
				t.Strict = strict
				t.ColumnsOK = true
				if !wr {
					for i := range cols {
						if cols[i].IsRowidAlias() {
							t.RowidAlias = i
							break
						}
					}
				}
				if !wr {
					for _, cc := range cols {
						if cc.Autoincrement {
							t.Autoincrement = true
							break
						}
					}
				}
				if !wr {
					for _, c := range cons {
						if c.Kind == "PRIMARY" && len(c.Columns) > 0 {
							t.UniqueSets = append(t.UniqueSets, append([]string(nil), c.Columns...))
						}
					}
					for _, c := range cols {
						if c.PK && !c.IsRowidAlias() {
							t.UniqueSets = append(t.UniqueSets, []string{c.Name})
						}
					}
				}
				for _, c := range cols {
					if c.Check != "" {
						t.Checks = append(t.Checks, c.Check)
					}
					if c.Unique {
						t.UniqueSets = append(t.UniqueSets, []string{c.Name})
					}
				}
				for _, c := range cons {
					if c.Kind == "CHECK" && c.Check != "" {
						t.Checks = append(t.Checks, c.Check)
					}
					if c.Kind == "UNIQUE" && len(c.Columns) > 0 {
						t.UniqueSets = append(t.UniqueSets, append([]string(nil), c.Columns...))
					}
					if c.Kind == "FOREIGN" && c.Foreign != nil {
						fk := *c.Foreign
						fk.ChildColumns = append([]string(nil), c.Columns...)
						t.ForeignKeys = append(t.ForeignKeys, fk)
					}
				}
				for _, c := range cols {
					if c.References != nil {
						fk := *c.References
						fk.ChildColumns = []string{c.Name}
						t.ForeignKeys = append(t.ForeignKeys, fk)
					}
				}
				if wr {
					for _, c := range cons {
						if c.Kind == "PRIMARY" && len(c.Columns) > 0 {
							t.PKOrder = append([]string(nil), c.Columns...)
							break
						}
					}
					if len(t.PKOrder) == 0 {
						for _, c := range cols {
							if c.PK {
								t.PKOrder = append(t.PKOrder, c.Name)
							}
						}
					}
				}
			}
		}
		t.prepareExprs()
		out = append(out, t)
	}
	markShadowTables(out)
	db.storeEntries(entries)
	db.storeTables(out)
	return out, nil
}

// shadowSuffixes are the names a virtual table module appends for its own
// tables. SQLite's shell skips these in a dump, and so does this reader.
var shadowSuffixes = []string{
	"_data", "_idx", "_content", "_docsize", "_config",
	"_segments", "_segdir", "_stat", "_node", "_parent", "_rowid",
	// This engine's postings index for its own full text tables.
	"_postings", "_postings_meta",
}

// markShadowTables marks virtual tables and the shadow tables of a schema.
func markShadowTables(tables []*Table) {
	var virtuals []string
	for _, t := range tables {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(t.SQL)), "CREATE VIRTUAL TABLE") {
			t.Virtual = true
			if _, module, args, ok := parseCreateVirtualSQL(t.SQL); ok {
				t.Module = module
				t.ModuleArgs = args
				if module == "rtree" || module == "rtree_i32" {
					if cols, err := rtreeColumnDefs(args); err == nil {
						t.Columns = cols
						t.ColumnsOK = true
						t.RowidAlias = 0
					}
				}
				if isBasicFTSModule(module) {
					if cols, err := ftsColumnDefs(args); err == nil {
						t.Columns = cols
						t.ColumnsOK = true
					}
				}
			}
			virtuals = append(virtuals, strings.ToLower(t.Name))
		}
	}
	if len(virtuals) == 0 {
		return
	}
	for _, t := range tables {
		lower := strings.ToLower(t.Name)
		for _, v := range virtuals {
			if len(lower) <= len(v) || !strings.HasPrefix(lower, v) {
				continue
			}
			for _, suffix := range shadowSuffixes {
				if lower == v+suffix {
					t.Shadow = true
				}
			}
		}
	}
}

// RecordSlots lists, in declaration order, the column indexes whose values a
// row record holds. A VIRTUAL generated column is computed and has no slot,
// while a STORED generated column is part of the record.
func (t *Table) RecordSlots() []int {
	if t.slots != nil {
		return t.slots
	}
	slots := make([]int, 0, len(t.Columns))
	for i, c := range t.Columns {
		if c.Generated != "" && !c.Stored {
			continue
		}
		slots = append(slots, i)
	}
	return slots
}

// DumpColumns lists the column indexes an INSERT reproduces: every column
// except the generated ones, because SQLite recomputes them. This is what the
// shell's .dump writes.
func (t *Table) DumpColumns() []int {
	if t.dumpCols != nil {
		return t.dumpCols
	}
	out := make([]int, 0, len(t.Columns))
	for i, c := range t.Columns {
		if c.Generated != "" {
			continue
		}
		out = append(out, i)
	}
	return out
}

// ScanTable calls fn for every row of t in key order: rowid order for an
// ordinary table, primary key order for a WITHOUT ROWID one (whose rowid
// argument is 0). The Values passed to fn alias a per-row payload and must not
// be retained.
func (db *DB) ScanTable(t *Table, fn func(rowid int64, vals []Value) error) error {
	lease3, err := db.readLock()
	if err != nil {
		return err
	}
	defer db.readUnlock(lease3)
	return db.scanTable(t, fn)
}

func (db *DB) scanTable(t *Table, fn func(rowid int64, vals []Value) error) error {
	return db.scanTableStored(t, func(rowid int64, vals []Value, _ int) error {
		return fn(rowid, vals)
	})
}

// ScanTableStored is ScanTable with the number of values the row's record
// actually holds. A column added by ALTER TABLE is absent from the records
// written before it, and SQLite reads such a column as its declared default;
// the dump needs to know which columns are absent to replay that default.
func (db *DB) ScanTableStored(t *Table, fn func(rowid int64, vals []Value, stored int) error) error {
	lease4, err := db.readLock()
	if err != nil {
		return err
	}
	defer db.readUnlock(lease4)
	return db.scanTableStored(t, fn)
}

func tableValuesFromStored(tab *Table, rowid int64, stored []Value) ([]Value, error) {
	slots := tab.RecordSlots()
	if len(tab.Columns) == 0 {
		// An unparsed table (the schema table itself) passes its record
		// through unchanged.
		return stored, nil
	}
	if len(slots) == len(tab.Columns) && len(tab.Columns) == len(stored) {
		// The record already lines up with the declared columns, and stored is
		// a fresh slice per row, so it can be used as is.
		return stored, nil
	}
	out := make([]Value, len(tab.Columns))
	for k, ci := range slots {
		if k < len(stored) && ci < len(out) {
			out[ci] = stored[k]
		}
	}
	for i, c := range tab.Columns {
		if c.Generated == "" || c.Stored {
			continue
		}
		var e qexpr
		if tab.genExprs != nil {
			e = tab.genExprs[i]
		}
		if e == nil {
			var err error
			e, err = parseExprText(c.Generated)
			if err != nil {
				return nil, err
			}
			if err := resolveExpr(e, tab); err != nil {
				return nil, err
			}
		}
		v, err := e.eval(rowid, out)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func tableRecordValues(tab *Table, vals []Value) []Value {
	slots := tab.RecordSlots()
	if len(slots) == len(tab.Columns) {
		return vals
	}
	out := make([]Value, 0, len(slots))
	for _, ci := range slots {
		if ci < len(vals) {
			out = append(out, vals[ci])
		} else {
			out = append(out, Null())
		}
	}
	return out
}

// scanTableReuse and scanTableReuseReverse are the reused-buffer variants of
// scanTable and scanTableReverse for runQuery.
func (db *DB) scanTableReuse(t *Table, fn func(int64, []Value) error) error {
	return db.scanTableStoredInto(t, false, fn)
}

func (db *DB) scanTableReuseReverse(t *Table, fn func(int64, []Value) error) error {
	return db.scanTableStoredInto(t, true, fn)
}

// scanTableReverse walks a table from its largest rowid downwards.
func (db *DB) scanTableReverse(t *Table, fn func(rowid int64, vals []Value) error) error {
	return db.scanTableStoredDir(t, true, func(rowid int64, vals []Value, _ int) error {
		return fn(rowid, vals)
	})
}

func (db *DB) scanTableStored(t *Table, fn func(rowid int64, vals []Value, stored int) error) error {
	return db.scanTableStoredDir(t, false, fn)
}

func (db *DB) scanTableStoredDir(t *Table, reverse bool, fn func(rowid int64, vals []Value, stored int) error) error {
	return db.scanTableStoredDirMode(t, reverse, false, fn)
}

// scanTableStoredInto walks the table and decodes each record into a buffer
// that is reused for the next row, so a scan that does not keep the values
// allocates nothing per row. The slice passed to fn is only valid until fn
// returns.
func (db *DB) scanTableStoredInto(t *Table, reverse bool, fn func(rowid int64, vals []Value) error) error {
	return db.scanTableStoredDirMode(t, reverse, true, func(rowid int64, vals []Value, _ int) error {
		return fn(rowid, vals)
	})
}

func (db *DB) scanTableStoredDirMode(t *Table, reverse, reuse bool, fn func(rowid int64, vals []Value, stored int) error) error {
	if t.RootPage == 0 {
		return nil
	}
	if t.WithoutRowid {
		return db.scanWithoutRowid(t, fn)
	}
	// A scan reads through a pinned generation, so a commit in this process cannot change
	// the pages it walks half way through: the pages the commit overwrites are recorded in
	// the generation pinned here.
	rc := db.pinRead()
	defer rc.release()
	cur, err := db.newTableCursorIn(t.RootPage, rc)
	if err != nil {
		return err
	}
	cur.rev = reverse
	var buf []Value
	if reuse {
		buf = make([]Value, 0, len(t.Columns)+1)
	}
	for {
		rowid, payload, err := cur.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		stored, err := DecodeRecordInto(buf, payload)
		if err != nil {
			return fmt.Errorf("%s: rowid %d: %w", t.Name, rowid, err)
		}
		buf = stored[:0]
		vals, err := tableValuesFromStored(t, rowid, stored)
		if err != nil {
			return err
		}
		if err := fn(rowid, vals, len(stored)); err != nil {
			return err
		}
	}
}

// scanWithoutRowid walks the table's primary key b-tree. A WITHOUT ROWID
// record stores the primary key columns first, then the other columns in
// declaration order, so the values are put back into declaration order before
// the caller sees them.
func (db *DB) scanWithoutRowid(t *Table, fn func(rowid int64, vals []Value, stored int) error) error {
	return db.scanWithoutRowidDir(t, false, fn)
}

// scanWithoutRowidReverse walks a WITHOUT ROWID table from its largest key downwards, which is
// what ORDER BY <primary key> DESC needs.
func (db *DB) scanWithoutRowidReverse(t *Table, fn func(rowid int64, vals []Value, stored int) error) error {
	return db.scanWithoutRowidDir(t, true, fn)
}

func (db *DB) scanWithoutRowidDir(t *Table, reverse bool, fn func(rowid int64, vals []Value, stored int) error) error {
	cur, err := db.NewIndexCursor(t.RootPage)
	if err != nil {
		return err
	}
	cur.rev = reverse
	for {
		payload, err := cur.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := db.withoutRowidVisit(t, payload, fn); err != nil {
			return err
		}
	}
}

// scanWithoutRowidPrefix walks the rows of a WITHOUT ROWID table whose key starts with the given
// values, which is what WHERE on a leading run of the primary key needs: one seek instead of a
// scan of the table.
func (db *DB) scanWithoutRowidPrefix(t *Table, prefix []Value, fn func(rowid int64, vals []Value, stored int) error) error {
	if len(prefix) == 0 || !t.ColumnsOK || len(t.PKOrder) == 0 {
		return db.scanWithoutRowidDir(t, false, fn)
	}
	cur, err := db.NewIndexCursor(t.RootPage)
	if err != nil {
		return err
	}
	if err := cur.SeekPrefix(prefix); err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	for {
		payload, err := cur.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		// The seek lands on the first key at or after the prefix; the run ends at the
		// first key that does not start with it.
		vals, derr := DecodeRecord(payload)
		if derr != nil {
			return fmt.Errorf("%s: %w", t.Name, derr)
		}
		if !recordHasPrefix(vals, prefix) {
			return nil
		}
		if err := db.withoutRowidVisit(t, payload, fn); err != nil {
			return err
		}
	}
}

// recordHasPrefix reports whether the stored key starts with the given values, comparing the way
// the key order does.
func recordHasPrefix(vals, prefix []Value) bool {
	if len(vals) < len(prefix) {
		return false
	}
	for i := range prefix {
		if compareIndexValue(vals[i], prefix[i], "") != 0 {
			return false
		}
	}
	return true
}

// withoutRowidVisit decodes one stored row into declaration order and hands it to fn.
func (db *DB) withoutRowidVisit(t *Table, payload []byte, fn func(rowid int64, vals []Value, stored int) error) error {
	vals, err := DecodeRecord(payload)
	if err != nil {
		return fmt.Errorf("%s: %w", t.Name, err)
	}
	if !t.ColumnsOK || len(t.PKOrder) == 0 {
		// Without the column list the stored order is the best we have.
		return fn(0, vals, len(vals))
	}
	pkPos := make(map[string]int, len(t.PKOrder))
	for i, name := range t.PKOrder {
		pkPos[strings.ToLower(name)] = i
	}
	// The non-key columns follow the primary key columns in declaration order.
	out := make([]Value, len(t.Columns))
	next := len(t.PKOrder)
	for i, c := range t.Columns {
		if p, ok := pkPos[strings.ToLower(c.Name)]; ok {
			if p < len(vals) {
				out[i] = vals[p]
			}
			continue
		}
		if next < len(vals) {
			out[i] = vals[next]
		}
		next++
	}
	return fn(0, out, len(vals))
}

// ---------------------------------------------------------------------------
// CREATE TABLE parsing
//
// The CREATE TABLE parser names the columns, resolves constraints and finds
// the rowid alias.

type lex struct {
	s string
	i int
}

func isWordByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case c == '_', c == '$', c >= 0x80:
		return true
	}
	return false
}

func (l *lex) skip() {
	for l.i < len(l.s) {
		c := l.s[l.i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			l.i++
		case c == '-' && l.i+1 < len(l.s) && l.s[l.i+1] == '-':
			l.i += 2
			for l.i < len(l.s) && l.s[l.i] != '\n' {
				l.i++
			}
		case c == '/' && l.i+1 < len(l.s) && l.s[l.i+1] == '*':
			l.i += 2
			for l.i+1 < len(l.s) && !(l.s[l.i] == '*' && l.s[l.i+1] == '/') {
				l.i++
			}
			if l.i+1 < len(l.s) {
				l.i += 2
			}
			continue
		default:
			return
		}
	}
}

func (l *lex) eof() bool {
	l.skip()
	return l.i >= len(l.s)
}

// word advances past kw when the next token is that keyword.
func (l *lex) word(kw string) bool {
	l.skip()
	j := l.i
	for j < len(l.s) && isWordByte(l.s[j]) {
		j++
	}
	if !strings.EqualFold(l.s[l.i:j], kw) {
		return false
	}
	l.i = j
	return true
}

// peekWord reports whether the next token is kw, without consuming it.
func (l *lex) peekWord(kw string) bool {
	save := l.i
	ok := l.word(kw)
	l.i = save
	return ok
}

// ident parses a bare, "double quoted", `back quoted` or [bracketed] name.
func (l *lex) ident() (string, bool) {
	l.skip()
	if l.i >= len(l.s) {
		return "", false
	}
	switch c := l.s[l.i]; c {
	case '"', '`', '\'':
		// SQLite writes its own shadow table names with single quotes and
		// accepts a quoted string as an identifier in a DDL name position.
		return l.quoted(c)
	case '[':
		l.i++
		start := l.i
		for l.i < len(l.s) && l.s[l.i] != ']' {
			l.i++
		}
		if l.i >= len(l.s) {
			return "", false
		}
		name := l.s[start:l.i]
		l.i++
		return name, true
	}
	start := l.i
	for l.i < len(l.s) && isWordByte(l.s[l.i]) {
		l.i++
	}
	if l.i == start {
		return "", false
	}
	return l.s[start:l.i], true
}

func (l *lex) quoted(q byte) (string, bool) {
	l.i++
	var b strings.Builder
	for l.i < len(l.s) {
		c := l.s[l.i]
		if c == q {
			if l.i+1 < len(l.s) && l.s[l.i+1] == q {
				b.WriteByte(q)
				l.i += 2
				continue
			}
			l.i++
			return b.String(), true
		}
		b.WriteByte(c)
		l.i++
	}
	return "", false
}

// skipToken advances past one token, including string literals, so keyword
// scans never match text inside quotes.
func (l *lex) skipToken() bool {
	l.skip()
	if l.i >= len(l.s) {
		return false
	}
	switch l.s[l.i] {
	case '\'', '"', '`':
		_, _ = l.quoted(l.s[l.i])
		return true
	case '[':
		_, _ = l.ident()
		return true
	}
	if _, ok := l.ident(); ok {
		return true
	}
	l.i++
	return true
}

func (l *lex) punct(c byte) bool {
	l.skip()
	if l.i < len(l.s) && l.s[l.i] == c {
		l.i++
		return true
	}
	return false
}

const constraintKeywords = "CONSTRAINT PRIMARY NOT NULL UNIQUE CHECK DEFAULT COLLATE REFERENCES GENERATED AS"

// ParseCreateTable extracts the columns of a CREATE TABLE statement.
func ParseCreateTable(sql string) (cols []Column, withoutRowid, strict bool, err error) {
	cols, _, withoutRowid, strict, err = ParseCreateTableFull(sql)
	return cols, withoutRowid, strict, err
}

// ParseCreateTableFull parses a CREATE TABLE statement, returning the columns
// and the table level constraints.
func ParseCreateTableFull(sql string) (cols []Column, cons []TableConstraint, withoutRowid, strict bool, err error) {
	l := &lex{s: sql}
	if !l.word("CREATE") {
		return nil, nil, false, false, errf("not a CREATE statement")
	}
	l.word("TEMP")
	l.word("TEMPORARY")
	if !l.word("TABLE") {
		return nil, nil, false, false, errf("missing TABLE")
	}
	if l.word("IF") {
		l.word("NOT")
		l.word("EXISTS")
	}
	if _, ok := l.ident(); !ok {
		return nil, nil, false, false, errf("missing table name")
	}
	if l.punct('.') {
		if _, ok := l.ident(); !ok {
			return nil, nil, false, false, errf("missing table name after schema")
		}
	}
	l.skip()
	open := l.i
	if l.eof() || l.s[open] != '(' {
		return nil, nil, false, false, errf("missing column list")
	}
	body, rest, ok := splitParens(sql, open)
	if !ok {
		return nil, nil, false, false, errf("unbalanced column list")
	}
	for _, part := range splitTopLevel(body) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if isTableConstraint(part) {
			if tc, ok := parseTableConstraint(part); ok {
				cons = append(cons, tc)
			}
			continue
		}
		col, ok := parseColumnDef(part)
		if !ok {
			continue
		}
		cols = append(cols, col)
	}
	up := strings.ToUpper(rest)
	withoutRowid = strings.Contains(up, "WITHOUT ROWID")
	strict = hasWord(rest, "STRICT")
	return cols, cons, withoutRowid, strict, nil
}

// parseTableConstraint parses CONSTRAINT name? PRIMARY KEY (...) and UNIQUE (...)
// and CHECK (...).
func parseTableConstraint(part string) (TableConstraint, bool) {
	var tc TableConstraint
	l := &lex{s: part}
	if l.word("CONSTRAINT") {
		if _, ok := l.ident(); !ok {
			return tc, false
		}
	}
	switch {
	case l.word("PRIMARY"):
		l.word("KEY")
		tc.Kind = "PRIMARY"
	case l.word("UNIQUE"):
		tc.Kind = "UNIQUE"
	case l.word("CHECK"):
		tc.Kind = "CHECK"
		l.skip()
		if l.eof() || l.s[l.i] != '(' {
			return tc, false
		}
		inner, _, ok := splitParens(l.s, l.i)
		if !ok {
			return tc, false
		}
		tc.Check = strings.TrimSpace(inner)
		return tc, true
	case l.word("FOREIGN"):
		l.word("KEY")
		l.skip()
		if l.eof() || l.s[l.i] != '(' {
			return tc, false
		}
		inner, rest, ok := splitParens(l.s, l.i)
		if !ok {
			return tc, false
		}
		for _, name := range splitTopLevel(inner) {
			if name = unquoteName(name); name != "" {
				tc.Columns = append(tc.Columns, name)
			}
		}
		l = &lex{s: rest}
		if !l.word("REFERENCES") {
			return tc, false
		}
		tc.Foreign = parseReferences(l.s[l.i:])
		tc.Kind = "FOREIGN"
		return tc, tc.Foreign != nil
	default:
		// FOREIGN KEY and anything else are accepted and ignored.
		return tc, false
	}
	l.skip()
	if l.eof() || l.s[l.i] != '(' {
		return tc, false
	}
	inner, rest, ok := splitParens(l.s, l.i)
	if !ok {
		return tc, false
	}
	for _, name := range splitTopLevel(inner) {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		col, coll := splitColumnCollate(name)
		tc.Columns = append(tc.Columns, unquoteName(col))
		tc.Collations = append(tc.Collations, coll)
	}
	tc.Conflict = conflictAction(rest)
	return tc, len(tc.Columns) > 0
}

// splitColumnCollate splits "name COLLATE collation" (and a trailing ASC or
// DESC) into the column name and the collation name.
func splitColumnCollate(part string) (string, string) {
	name := strings.TrimSpace(part)
	coll := ""
	if i := findTopLevelKeyword(name, "COLLATE"); i >= 0 {
		rest := strings.TrimSpace(name[i+len("COLLATE"):])
		name = strings.TrimSpace(name[:i])
		fields := strings.Fields(rest)
		if len(fields) > 0 && !strings.EqualFold(fields[0], "ASC") && !strings.EqualFold(fields[0], "DESC") {
			coll = strings.ToUpper(fields[0])
		}
	}
	// A trailing sort direction is not part of the column name.
	fields := strings.Fields(name)
	if len(fields) > 1 {
		last := fields[len(fields)-1]
		if strings.EqualFold(last, "ASC") || strings.EqualFold(last, "DESC") {
			name = strings.TrimSpace(strings.TrimSuffix(name, last))
		}
	}
	return name, coll
}

// splitParens returns the text inside the parentheses starting at s[open] and
// the text after the matching close parenthesis.
func splitParens(s string, open int) (body, rest string, ok bool) {
	if open >= len(s) || s[open] != '(' {
		return "", "", false
	}
	depth := 0
	var quote byte
	for i := open; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				if i+1 < len(s) && s[i+1] == quote {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
		case '[':
			quote = ']'
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[open+1 : i], s[i+1:], true
			}
		}
	}
	return "", "", false
}

// splitTopLevel splits a column list on commas that are not inside
// parentheses or quotes.
func splitTopLevel(s string) []string {
	var parts []string
	depth := 0
	var quote byte
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				if i+1 < len(s) && s[i+1] == quote {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
		case '[':
			quote = ']'
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// unquoteName turns one column reference from a table constraint list into its
// bare name, so it matches the names the column definitions use.
func unquoteName(s string) string {
	s = strings.TrimSpace(s)
	l := &lex{s: s}
	if name, ok := l.ident(); ok {
		l.skip()
		if l.eof() {
			return name
		}
	}
	return s
}

func isTableConstraint(part string) bool {
	l := &lex{s: part}
	for _, kw := range []string{"CONSTRAINT", "PRIMARY", "UNIQUE", "CHECK", "FOREIGN"} {
		if l.peekWord(kw) {
			return true
		}
	}
	return false
}

func parseColumnDef(def string) (Column, bool) {
	var c Column
	l := &lex{s: def}
	name, ok := l.ident()
	if !ok {
		return c, false
	}
	c.Name = name
	l.skip()
	rest := def[l.i:]
	kw := findTopLevelKeyword(rest, constraintKeywords)
	typeText := rest
	cons := ""
	if kw >= 0 {
		typeText = rest[:kw]
		cons = rest[kw:]
	}
	c.Type = strings.TrimSpace(typeText)
	c.NotNull = hasWords(cons, "NOT", "NULL")
	c.Autoincrement = hasWord(cons, "AUTOINCREMENT")
	c.PK, c.PKDesc = pkDirection(cons)
	c.Default = defaultExpr(cons)
	c.Unique = hasWord(cons, "UNIQUE")
	c.Check = checkExpr(cons)
	c.Collate = collateName(cons)
	c.References = columnReference(cons)
	c.Generated, c.Stored = generatedExpr(cons)
	c.Conflict = conflictAction(cons)
	return c, true
}

// generatedExpr extracts the expression and storage kind from a GENERATED
// ALWAYS AS (...) clause, or a bare AS (...) clause.
func generatedExpr(cons string) (string, bool) {
	i := findTopLevelKeyword(cons, "AS")
	if i < 0 {
		return "", false
	}
	rest := strings.TrimSpace(cons[i+len("AS"):])
	if rest == "" || rest[0] != '(' {
		return "", false
	}
	body, after, ok := splitParens(rest, 0)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(body), hasWord(after, "STORED")
}

// conflictAction extracts the action of an ON CONFLICT clause, or "".
func conflictAction(cons string) string {
	i := findTopLevelKeyword(cons, "CONFLICT")
	if i < 0 {
		return ""
	}
	before := strings.TrimSpace(cons[:i])
	if !strings.HasSuffix(strings.ToUpper(before), "ON") {
		return ""
	}
	after := strings.Fields(cons[i+len("CONFLICT"):])
	if len(after) == 0 {
		return ""
	}
	switch a := strings.ToUpper(after[0]); a {
	case "ROLLBACK", "ABORT", "FAIL", "IGNORE", "REPLACE":
		return a
	}
	return ""
}

// columnReference finds a column level REFERENCES clause in the constraint
// text.
func columnReference(cons string) *ForeignKey {
	l := &lex{s: cons}
	for !l.eof() {
		if l.word("REFERENCES") {
			return parseReferences(l.s[l.i:])
		}
		l.skipToken()
	}
	return nil
}

// parseReferences parses the text after REFERENCES: a table, an optional column
// list, and the ON DELETE and ON UPDATE actions.
func parseReferences(text string) *ForeignKey {
	fk := &ForeignKey{}
	l := &lex{s: text}
	name, ok := l.ident()
	if !ok {
		return nil
	}
	fk.Table = name
	l.skip()
	if !l.eof() && l.s[l.i] == '(' {
		inner, rest, ok := splitParens(l.s, l.i)
		if !ok {
			return fk
		}
		for _, c := range splitTopLevel(inner) {
			if c = strings.TrimSpace(c); c != "" {
				fk.Columns = append(fk.Columns, c)
			}
		}
		l = &lex{s: rest}
	}
	for {
		l.skip()
		if l.eof() {
			break
		}
		if l.word("DEFERRABLE") {
			fk.Deferrable = true
			continue
		}
		if l.word("NOT") {
			l.word("FOR")
			l.word("EACH")
			l.word("ROW")
			continue
		}
		if l.word("INITIALLY") {
			if l.word("DEFERRED") {
				fk.Deferred = true
			} else {
				l.word("IMMEDIATE")
			}
			continue
		}
		if !l.word("ON") {
			l.skipToken()
			continue
		}
		switch {
		case l.word("DELETE"):
			fk.OnDelete = parseFKAction(l)
		case l.word("UPDATE"):
			fk.OnUpdate = parseFKAction(l)
		default:
			l.skipToken()
		}
	}
	return fk
}

// parseFKAction reads one referential action.
func parseFKAction(l *lex) string {
	switch {
	case l.word("CASCADE"):
		return "CASCADE"
	case l.word("RESTRICT"):
		return "RESTRICT"
	case l.word("NO"):
		l.word("ACTION")
		return "NO ACTION"
	case l.word("SET"):
		switch {
		case l.word("NULL"):
			return "SET NULL"
		case l.word("DEFAULT"):
			return "SET DEFAULT"
		}
		return "SET"
	}
	return ""
}

// collateName returns the name of a column level COLLATE clause.
func collateName(cons string) string {
	l := &lex{s: cons}
	for !l.eof() {
		if l.word("COLLATE") {
			l.skip()
			name, ok := l.ident()
			if !ok {
				return ""
			}
			return strings.ToUpper(name)
		}
		l.skipToken()
	}
	return ""
}

// checkExpr returns the text inside a column level CHECK (...).
func checkExpr(cons string) string {
	l := &lex{s: cons}
	for !l.eof() {
		if l.word("CHECK") {
			l.skip()
			if l.eof() || l.s[l.i] != '(' {
				return ""
			}
			inner, _, ok := splitParens(l.s, l.i)
			if !ok {
				return ""
			}
			return strings.TrimSpace(inner)
		}
		l.skipToken()
	}
	return ""
}

// defaultExpr returns the text of a column DEFAULT clause. SQLite only allows
// constant defaults in ALTER TABLE ADD COLUMN, so the text can be replayed
// when a stored record omits the column.
func defaultExpr(cons string) string {
	l := &lex{s: cons}
	for !l.eof() {
		if l.word("DEFAULT") {
			start := l.i
			kw := findTopLevelKeyword(cons[start:], constraintKeywords)
			end := len(cons)
			if kw >= 0 {
				end = start + kw
			}
			return strings.TrimSpace(cons[start:end])
		}
		l.skipToken()
	}
	return ""
}

// findTopLevelKeyword returns the offset of the first of the space separated
// keywords that appears outside parentheses and quotes, or -1.
func findTopLevelKeyword(s, keywords string) int {
	var quote byte
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				if i+1 < len(s) && s[i+1] == quote {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
			continue
		case '[':
			quote = ']'
			continue
		case '(':
			depth++
			continue
		case ')':
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth > 0 || i > 0 && isWordByte(s[i-1]) {
			continue
		}
		for _, kw := range strings.Fields(keywords) {
			if len(s)-i < len(kw) || !strings.EqualFold(s[i:i+len(kw)], kw) {
				continue
			}
			if i+len(kw) < len(s) && isWordByte(s[i+len(kw)]) {
				continue
			}
			return i
		}
	}
	return -1
}

func hasWord(s, kw string) bool {
	l := &lex{s: s}
	for !l.eof() {
		if l.word(kw) {
			return true
		}
		l.skipToken()
	}
	return false
}

// hasWords reports whether the contiguous token sequence words appears.
func hasWords(s string, words ...string) bool {
	l := &lex{s: s}
	for !l.eof() {
		save := l.i
		matched := 0
		for matched < len(words) && l.word(words[matched]) {
			matched++
		}
		if matched == len(words) {
			return true
		}
		l.i = save
		l.skipToken()
	}
	return false
}

// pkDirection reports a column level PRIMARY KEY and whether it is DESC, which
// suppresses the rowid alias.
func pkDirection(cons string) (pk, desc bool) {
	l := &lex{s: cons}
	for !l.eof() {
		if l.word("PRIMARY") {
			if l.word("KEY") {
				pk = true
				l.skip()
				if l.peekWord("DESC") {
					return true, true
				}
				return true, false
			}
			continue
		}
		l.skipToken()
	}
	return false, false
}

// virtualTableColumns returns the columns a virtual table's module defines. Only
// the modules whose columns are fixed are listed; the rest answer queries through
// their own relations and refuse writes.
func virtualTableColumns(module, args string) []Column {
	switch module {
	case "fts5vocab":
		if _, mode, err := fts5VocabSpec(args); err == nil {
			return fts5VocabColumns(mode)
		}
	case "fts4aux":
		return []Column{{Name: "term", Type: "TEXT"}, {Name: "col"}, {Name: "documents", Type: "INTEGER"}, {Name: "occurrences", Type: "INTEGER"}}
	case "fts3tokenize":
		return []Column{{Name: "input", Type: "TEXT"}, {Name: "token", Type: "TEXT"}, {Name: "start", Type: "INTEGER"}, {Name: "end", Type: "INTEGER"}, {Name: "position", Type: "INTEGER"}}
	case "generate_series":
		return []Column{{Name: "value"}, {Name: "start"}, {Name: "stop"}, {Name: "step"}}
	case "json_each", "json_tree":
		return []Column{{Name: "key"}, {Name: "value"}, {Name: "type"}, {Name: "atom"}, {Name: "id"}, {Name: "parent"}, {Name: "fullkey"}, {Name: "path"}}
	case "sqlite_dbpage":
		return []Column{{Name: "pgno"}, {Name: "data"}}
	case "dbstat":
		return []Column{{Name: "name"}, {Name: "path"}, {Name: "pageno"}, {Name: "pagetype"}, {Name: "ncell"}, {Name: "payload"}, {Name: "unused"}, {Name: "mx_payload"}, {Name: "pgoffset"}, {Name: "pgsize"}, {Name: "aggregate"}}
	case "zipfile":
		return []Column{{Name: "name"}, {Name: "mode"}, {Name: "mtime"}, {Name: "sz"}, {Name: "rawdata"}, {Name: "data"}, {Name: "method"}, {Name: "crc32"}}
	}
	return nil
}
