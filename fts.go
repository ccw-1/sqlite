package sqlite

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ftsColumnDefs parses the column part of an fts5 module argument list.
// Options of the form name=value are ignored by this basic module.
func ftsColumnDefs(args string) ([]Column, error) {
	parts := splitTopLevel(args)
	var cols []Column
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || findTopLevelByte(part, '=') >= 0 {
			continue
		}
		name, _, err := scanName(part, 0)
		if err != nil || name == "" {
			return nil, fmt.Errorf("%w: fts5 column", ErrSyntax)
		}
		cols = append(cols, Column{Name: name, Type: "TEXT"})
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("%w: fts5 needs columns", ErrSyntax)
	}
	return cols, nil
}

func findTopLevelByte(s string, want byte) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case '\'', '"':
			q := s[i]
			i++
			for i < len(s) {
				if s[i] == q {
					break
				}
				i++
			}
		default:
			if depth == 0 && s[i] == want {
				return i
			}
		}
	}
	return -1
}

// ftsShadowName is the table that holds the documents of a full text table:
// %_content, the name the C library uses.
func ftsShadowName(name string) string { return ftsContentName(name) }

func isBasicFTSModule(module string) bool {
	return module == "fts3" || module == "fts4" || module == "fts5"
}

// ftsOptions holds the content options of an fts5 table. An empty content
// means the table stores its own text. contentSet with an empty value makes a
// contentless table.
type ftsOptions struct {
	content      string
	contentSet   bool
	contentRowid string
	// contentlessDelete accepts DELETE and UPDATE on a contentless table. The C library
	// keeps a per-document origin and a tombstone hash for it; this engine keeps the
	// origin (so the file has the C library's shape) and rewrites the postings on a
	// delete instead of tombstoning them.
	contentlessDelete bool
	// columnsize is 1 unless columnsize=0 was given.
	columnsize int
}

func (o ftsOptions) contentless() bool { return o.contentSet && o.content == "" }
func (o ftsOptions) external() bool    { return o.contentSet && o.content != "" }

// ftsOptionsFor reads the content options of a full text table.
func ftsOptionsFor(tab *Table) ftsOptions {
	// Sizes are kept unless columnsize=0 says otherwise, so the default is 1.
	o := ftsOptions{columnsize: 1}
	if tab == nil || tab.Module != "fts5" {
		return o
	}
	for _, part := range splitTopLevel(tab.ModuleArgs) {
		part = strings.TrimSpace(part)
		eq := findTopLevelByte(part, '=')
		if eq < 0 {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(part[:eq]))
		value := strings.TrimSpace(part[eq+1:])
		if len(value) >= 2 && (value[0] == '\'' || value[0] == '"') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		switch name {
		case "content":
			o.content = value
			o.contentSet = true
		case "content_rowid":
			o.contentRowid = value
		case "contentless_delete":
			o.contentlessDelete = value != "0"
		case "columnsize":
			if value == "0" {
				o.columnsize = 0
			}
		}
	}
	return o
}

// ftsContentColumn finds a column of the content table by name.
func ftsContentColumn(tab *Table, name string) int {
	for i, c := range tab.Columns {
		if strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

// ftsContentRowidColumn validates content_rowid and returns the column that holds the
// document id, or "" when the option is absent. The C library accepts any INTEGER column
// there, not only the rowid alias, and a table it created that way has to read here, so
// any integer column is accepted. Writing such a table is refused separately, because this
// engine's rebuild takes the document id from the table rowid.
func ftsContentRowidColumn(tab *Table, o ftsOptions) (string, error) {
	if o.contentRowid == "" {
		return "", nil
	}
	if isRowidName(o.contentRowid) {
		return o.contentRowid, nil
	}
	// No type or existence check here: the C library accepts any name at CREATE and simply
	// reads integers from it, so refusing one would make a schema the C library accepts
	// unreadable here. A caller that needs the column takes -1 for a name it cannot find.
	if ci := columnIndex(tab, o.contentRowid); ci >= 0 {
		return tab.Columns[ci].Name, nil
	}
	return o.contentRowid, nil
}

// ftsContentRowidIsTableRowid reports whether the document id of an external content table
// comes from the content table's rowid, which is the only shape this engine writes: a
// rebuild takes the id from the row it scans.
func ftsContentRowidIsTableRowid(tab *Table, o ftsOptions) bool {
	if o.contentRowid == "" || isRowidName(o.contentRowid) {
		return true
	}
	if tab.RowidAlias >= 0 && tab.RowidAlias < len(tab.Columns) && strings.EqualFold(tab.Columns[tab.RowidAlias].Name, o.contentRowid) {
		return true
	}
	return false
}

// ftsRelationRowwidth reports whether the relation rows carry hidden text
// columns after the visible ones.
func ftsRelationHidesText(tab *Table) bool {
	o := ftsOptionsFor(tab)
	return o.contentless() || o.external()
}

func (db *DB) ftsDMLTarget(stmt string) (string, bool, error) {
	name, _, _, ok := zipDMLTarget(stmt)
	if !ok {
		return "", false, nil
	}
	tab, err := db.tableLookup(name)
	if err != nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return "", false, nil
	}
	if err := ftsCheckDML(tab, stmt); err != nil {
		return "", false, err
	}
	if db.ftsIsCFormat(tab) && !db.ownsFTSTable(tab) && !ftsWriteSafe(tab) {
		return "", false, fmt.Errorf("%w: writing a %s full text table created by another SQLite build",
			ErrUnsupported, ftsContentKind(tab))
	}
	out, err := ftsRewriteDML(stmt, tab)
	if err != nil {
		return "", false, err
	}
	return out, true, nil
}

func (t *Tx) ftsCFormat(tab *Table) bool {
	if t.db != nil {
		return t.db.ftsIsCFormat(tab)
	}
	return false
}

func (t *Tx) ftsDMLTarget(stmt string) (string, bool, error) {
	name, _, _, ok := zipDMLTarget(stmt)
	if !ok {
		return "", false, nil
	}
	tab := t.tables[foldName(name)]
	if tab == nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return "", false, nil
	}
	if err := ftsCheckDML(tab, stmt); err != nil {
		return "", false, err
	}
	if t.ftsCFormat(tab) && !t.ownsFTS(tab) && !ftsWriteSafe(tab) {
		return "", false, fmt.Errorf("%w: writing a %s full text table created by another SQLite build",
			ErrUnsupported, ftsContentKind(tab))
	}
	out, err := ftsRewriteDML(stmt, tab)
	if err != nil {
		return "", false, err
	}
	return out, true, nil
}

// ftsCheckDML refuses the statements a contentless table does not accept.
func ftsCheckDML(tab *Table, stmt string) error {
	o := ftsOptionsFor(tab)
	if !o.contentless() {
		return nil
	}
	if o.contentlessDelete {
		// contentless_delete=1 exists so a contentless table accepts DELETE and UPDATE.
		// This engine rewrites the postings for them, which needs no text.
		return nil
	}
	i := skipSpace(stmt, 0)
	verb := ""
	switch {
	case hasWordAt(stmt, i, "DELETE"):
		verb = "DELETE"
	case hasWordAt(stmt, i, "UPDATE"):
		verb = "UPDATE"
	}
	if verb != "" {
		return fmt.Errorf("cannot %s from contentless fts5 table: %s", verb, tab.Name)
	}
	return nil
}

// ftsIsCFormat reports that an fts table was written by another SQLite build,
// whose index blocks this engine does not maintain. Such a table is read-only
// here.
func (db *DB) ftsIsCFormat(tab *Table) bool {
	if _, ok := db.ftsCFormatContent(tab); ok {
		return true
	}
	// An external content or contentless table has no %_content, but the
	// inverted index tables are there.
	if shadow, err := db.tableLookup(ftsShadowName(tab.Name)); err == nil && shadow != nil {
		for _, c := range shadow.Columns {
			if strings.EqualFold(c.Name, "block") {
				return true
			}
		}
	}
	if idx, err := db.tableLookup(ftsIdxName(tab.Name)); err == nil && idx != nil {
		return true
	}
	return false
}

// ftsCFormatContent reports the content table of an fts table written by
// another SQLite build, whose index lives in %_data blocks and whose documents
// are in %_content.
func (db *DB) ftsCFormatContent(tab *Table) (*Table, bool) {
	if content, err := db.tableLookup(tab.Name + "_content"); err == nil && content != nil {
		return content, true
	}
	return nil, false
}

func (db *DB) ftsRelation(tab *Table, filter map[int64]bool) ([]string, [][]Value, error) {
	// A table written by the C library keeps its documents in %_content (or in
	// an external content table); the %_data blocks are its inverted index,
	// which this engine reads by scanning that content instead.
	if db.ftsIsCFormat(tab) && !db.ownsFTSTable(tab) {
		switch {
		case ftsOptionsFor(tab).contentless():
			return nil, nil, fmt.Errorf("%w: contentless full text table %s written by another SQLite build", ErrUnsupported, tab.Name)
		case ftsOptionsFor(tab).external():
			return db.ftsExternalContentRelation(tab, filter)
		default:
			if content, ok := db.ftsCFormatContent(tab); ok {
				return db.ftsContentRelation(tab, content, filter)
			}
		}
	}
	shadow, err := db.tableLookup(ftsShadowName(tab.Name))
	if err != nil || shadow == nil {
		return nil, nil, fmt.Errorf("%w: %s", ErrNoTable, ftsShadowName(tab.Name))
	}
	if db.ftsIsCFormat(tab) && db.ownsFTSTable(tab) {
		// A table this engine maintains keeps its documents in %_content, even
		// when the declared options make them invisible.
		if content, ok := db.ftsCFormatContent(tab); ok {
			opts := ftsOptionsFor(tab)
			switch {
			case opts.contentless():
				return db.ftsContentlessRelation(tab, content, filter)
			case opts.external():
				// The declared content table must still exist and name a usable
				// rowid column, even though the text is read from the copy.
				declared, err := db.tableLookup(opts.content)
				if err != nil || declared == nil {
					return nil, nil, fmt.Errorf("%w: %s", ErrNoTable, opts.content)
				}
				if _, err := ftsContentRowidColumn(declared, opts); err != nil {
					return nil, nil, err
				}
				return db.ftsExternalContentRelationFor(tab, content, filter)
			}
			return db.ftsContentRelation(tab, content, filter)
		}
	}
	names := make([]string, len(tab.Columns))
	for i, c := range tab.Columns {
		names[i] = c.Name
	}
	opts := ftsOptionsFor(tab)
	var content *Table
	var contentCols []int
	if opts.external() {
		content, err = db.tableLookup(opts.content)
		if err != nil {
			return nil, nil, err
		}
		if _, err := ftsContentRowidColumn(content, opts); err != nil {
			return nil, nil, err
		}
		contentCols = make([]int, len(names))
		for i, n := range names {
			contentCols[i] = ftsContentColumn(content, n)
		}
	}
	var rows [][]Value
	visit := func(rowid int64, vals []Value) error {
		stored := make([]Value, len(names))
		for i := range names {
			if i < len(vals) {
				stored[i] = vals[i]
			} else {
				stored[i] = Null()
			}
		}
		out := make([]Value, len(names))
		switch {
		case opts.contentless():
			for i := range out {
				out[i] = Null()
			}
		case opts.external():
			row, exists, err := db.getRow(content, rowid)
			if err != nil {
				return err
			}
			for i := range out {
				if exists && contentCols[i] >= 0 && contentCols[i] < len(row) {
					out[i] = row[contentCols[i]]
				} else {
					out[i] = Null()
				}
			}
		default:
			copy(out, stored)
		}
		if opts.contentless() || opts.external() {
			out = append(out, stored...)
		}
		out = append(out, Int(rowid))
		rows = append(rows, out)
		return nil
	}
	if filter != nil && len(filter) <= ftsIndexFetchLimit {
		// The index named few documents: read those rows directly instead of
		// scanning the shadow table.
		db.ftsStats.used, db.ftsStats.scanned, db.ftsStats.returned = true, 0, 0
		ids := make([]int64, 0, len(filter))
		for id := range filter {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, id := range ids {
			vals, ok, err := db.getRow(shadow, id)
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				continue
			}
			db.ftsStats.scanned++
			db.ftsStats.returned++
			if err := visit(id, vals); err != nil {
				return nil, nil, err
			}
		}
		return names, rows, nil
	}
	if err := db.scanTable(shadow, visit); err != nil {
		return nil, nil, err
	}
	return names, rows, nil
}

// ftsTok is one token of a document together with its byte offsets in the
// original text. Highlight and snippet mark the original bytes, so the
// offsets matter.
type ftsTok struct {
	word  string
	start int
	end   int
}

// ftsTokenSpans tokenizes text with byte offsets. Letters and digits form a
// token, everything else separates tokens.
func ftsTokenSpans(s string) []ftsTok {
	var out []ftsTok
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			i += size
			continue
		}
		start := i
		var b strings.Builder
		for i < len(s) {
			r, size = utf8.DecodeRuneInString(s[i:])
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				break
			}
			b.WriteRune(r)
			i += size
		}
		out = append(out, ftsTok{word: strings.ToLower(b.String()), start: start, end: i})
	}
	return out
}

func ftsTokens(s string) []string {
	toks := ftsTokenSpans(s)
	if len(toks) == 0 {
		return nil
	}
	out := make([]string, len(toks))
	for i, t := range toks {
		out[i] = t.word
	}
	return out
}

type ftsTerm struct {
	words  []string
	prefix bool
	// anchor marks a term that must start a column (`^word`).
	anchor bool
}

type ftsQuery struct {
	op    byte // 0 term, '&', '|', '!', 'c' (column filter)
	term  *ftsTerm
	left  *ftsQuery
	right *ftsQuery
	// cols restricts the subtree to these columns, for `name : expr` and
	// `{a b} : expr`.
	cols []int
}

func parseFTSQuery(s string) (*ftsQuery, error) {
	return parseFTSQueryTok(s, nil)
}

func parseFTSQueryTok(s string, tk *ftsTokenizer) (*ftsQuery, error) {
	return parseFTSQueryCols(s, tk, nil)
}

// parseFTSQueryCols parses a full text query, resolving column filters against
// the given column names.
func parseFTSQueryCols(s string, tk *ftsTokenizer, cols []string) (*ftsQuery, error) {
	toks, err := ftsLex(s)
	if err != nil {
		return nil, err
	}
	p := &ftsParser{toks: toks, tk: tk, cols: cols}
	q, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.pos != len(p.toks) {
		return nil, fmt.Errorf("%w: trailing full text query", ErrSyntax)
	}
	return q, nil
}

func ftsLex(s string) ([]string, error) {
	var out []string
	for i := 0; i < len(s); {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		if c == '(' || c == ')' || c == '{' || c == '}' {
			out = append(out, string(c))
			i++
			continue
		}
		if c == '"' {
			j := i + 1
			for j < len(s) && s[j] != '"' {
				j++
			}
			if j >= len(s) {
				return nil, fmt.Errorf("%w: unterminated full text phrase", ErrSyntax)
			}
			out = append(out, s[i:j+1])
			i = j + 1
			continue
		}
		j := i
		for j < len(s) && s[j] != ' ' && s[j] != '\t' && s[j] != '\n' && s[j] != '\r' &&
			s[j] != ')' && s[j] != '(' && s[j] != '{' && s[j] != '}' && s[j] != ':' {
			j++
		}
		if j == i {
			// A bare `:` or similar punctuation token.
			j++
		}
		out = append(out, s[i:j])
		i = j
	}
	return out, nil
}

type ftsParser struct {
	toks []string
	pos  int
	tk   *ftsTokenizer
	cols []string
}

// columnIndex resolves a column filter name.
func (p *ftsParser) columnIndex(name string) int {
	for i, c := range p.cols {
		if strings.EqualFold(c, name) {
			return i
		}
	}
	return -1
}

func (p *ftsParser) peek() string {
	if p.pos < len(p.toks) {
		return p.toks[p.pos]
	}
	return ""
}

func (p *ftsParser) next() string {
	t := p.peek()
	if p.pos < len(p.toks) {
		p.pos++
	}
	return t
}

func (p *ftsParser) or() (*ftsQuery, error) {
	left, err := p.and()
	if err != nil {
		return nil, err
	}
	for strings.EqualFold(p.peek(), "OR") {
		p.next()
		right, err := p.and()
		if err != nil {
			return nil, err
		}
		left = &ftsQuery{op: '|', left: left, right: right}
	}
	return left, nil
}

func (p *ftsParser) and() (*ftsQuery, error) {
	left, err := p.not()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t == "" || strings.EqualFold(t, "OR") || t == ")" {
			return left, nil
		}
		if strings.EqualFold(t, "AND") {
			p.next()
		}
		right, err := p.not()
		if err != nil {
			return nil, err
		}
		left = &ftsQuery{op: '&', left: left, right: right}
	}
}

func (p *ftsParser) not() (*ftsQuery, error) {
	if strings.EqualFold(p.peek(), "NOT") {
		p.next()
		q, err := p.not()
		if err != nil {
			return nil, err
		}
		return &ftsQuery{op: '!', left: q}, nil
	}
	return p.primary()
}

// filter reads the operand of a column filter.
func (p *ftsParser) filter(cols []int) (*ftsQuery, error) {
	inner, err := p.primary()
	if err != nil {
		return nil, err
	}
	return &ftsQuery{op: 'c', cols: cols, left: inner}, nil
}

func (p *ftsParser) primary() (*ftsQuery, error) {
	t := p.next()
	if t == "" {
		return nil, fmt.Errorf("%w: full text query", ErrSyntax)
	}
	if t == "{" {
		var cols []int
		for {
			name := p.next()
			if name == "" {
				return nil, fmt.Errorf("%w: unterminated column set", ErrSyntax)
			}
			if name == "}" {
				break
			}
			i := p.columnIndex(name)
			if i < 0 {
				return nil, fmt.Errorf("%w: %s", ErrNoColumn, name)
			}
			cols = append(cols, i)
		}
		if len(cols) == 0 {
			return nil, fmt.Errorf("%w: empty column set", ErrSyntax)
		}
		if p.next() != ":" {
			return nil, fmt.Errorf("%w: expected : after a column set", ErrSyntax)
		}
		return p.filter(cols)
	}
	if p.peek() == ":" {
		i := p.columnIndex(t)
		if i < 0 {
			return nil, fmt.Errorf("%w: %s", ErrNoColumn, t)
		}
		p.next()
		return p.filter([]int{i})
	}
	if t == "(" {
		q, err := p.or()
		if err != nil {
			return nil, err
		}
		if p.next() != ")" {
			return nil, fmt.Errorf("%w: expected )", ErrSyntax)
		}
		return q, nil
	}
	prefix := strings.HasSuffix(t, "*")
	if prefix {
		t = strings.TrimSuffix(t, "*")
	}
	anchor := strings.HasPrefix(t, "^")
	if anchor {
		t = strings.TrimPrefix(t, "^")
	}
	phrase := strings.HasPrefix(t, "\"")
	if phrase {
		t = strings.Trim(t, "\"")
	}
	var words []string
	if p.tk != nil {
		words = p.tk.words(t)
	} else {
		words = ftsTokens(t)
	}
	// A token that yields no terms matches nothing, as in fts5 (for example a
	// two character word with the trigram tokenizer).
	return &ftsQuery{term: &ftsTerm{words: words, prefix: prefix, anchor: anchor}}, nil
}

// ftsMatchQuery reports whether a document, given as one token list per
// column, matches a parsed query.
func ftsMatchQuery(q *ftsQuery, doc [][]string) bool {
	return ftsMatchQueryCols(q, doc, nil)
}

// ftsMatchQueryCols evaluates a query over the allowed columns, nil meaning
// all of them.
func ftsMatchQueryCols(q *ftsQuery, doc [][]string, mask []bool) bool {
	if q == nil {
		return false
	}
	switch q.op {
	case '&':
		return ftsMatchQueryCols(q.left, doc, mask) && ftsMatchQueryCols(q.right, doc, mask)
	case '|':
		return ftsMatchQueryCols(q.left, doc, mask) || ftsMatchQueryCols(q.right, doc, mask)
	case '!':
		return !ftsMatchQueryCols(q.left, doc, mask)
	case 'c':
		inner := make([]bool, len(doc))
		for _, c := range q.cols {
			if c >= 0 && c < len(inner) && (mask == nil || mask[c]) {
				inner[c] = true
			}
		}
		return ftsMatchQueryCols(q.left, doc, inner)
	}
	t := q.term
	if t == nil || len(t.words) == 0 {
		return false
	}
	for c := range doc {
		if mask != nil && !mask[c] {
			continue
		}
		tokens := doc[c]
		if t.anchor {
			if ftsMatchTokensAt(t, tokens, 0) {
				return true
			}
			continue
		}
		for i := 0; i < len(tokens); i++ {
			if ftsMatchTokensAt(t, tokens, i) {
				return true
			}
		}
	}
	return false
}

// ftsMatchTokensAt matches a term's words starting at a token position.
func ftsMatchTokensAt(t *ftsTerm, tokens []string, i int) bool {
	if i+len(t.words) > len(tokens) {
		return false
	}
	for j, w := range t.words {
		got := tokens[i+j]
		if t.prefix && j == len(t.words)-1 {
			if !strings.HasPrefix(got, w) {
				return false
			}
			continue
		}
		if got != w {
			return false
		}
	}
	return true
}

// ftsContentRelation builds the rows of a full text table whose documents live
// in a %_content table (the layout another SQLite build writes).
// ftsStats records how many content rows the index filter let through, so a test can see
// that a search used the index rather than scanning. It lives on the database, so parallel
// tests and concurrent statements do not share it.
type ftsStats struct {
	used     bool
	scanned  int
	returned int
}

// ftsIndexFetchLimit bounds how many documents the index may name before the
// content scan is cheaper than one fetch per document.
const ftsIndexFetchLimit = 4096

func (db *DB) ftsContentRelation(tab *Table, content *Table, filter map[int64]bool) ([]string, [][]Value, error) {
	names := make([]string, len(tab.Columns))
	cols := make([]int, len(tab.Columns))
	for i, c := range tab.Columns {
		names[i] = c.Name
		// %_content holds id followed by c0, c1, ...
		cols[i] = 1 + i
		if ci := columnIndex(content, "c"+strconv.Itoa(i)); ci >= 0 {
			cols[i] = ci
		}
	}
	var rows [][]Value
	if filter != nil && len(filter) <= ftsIndexFetchLimit {
		// The index named few documents: fetch those rows directly instead of
		// scanning the content table.
		db.ftsStats.used, db.ftsStats.scanned, db.ftsStats.returned = true, 0, 0
		ids := make([]int64, 0, len(filter))
		for id := range filter {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, id := range ids {
			vals, ok, err := db.getRow(content, id)
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				continue
			}
			db.ftsStats.scanned++
			db.ftsStats.returned++
			doc := make([]Value, len(names))
			for i := range names {
				if cols[i] >= 0 && cols[i] < len(vals) {
					doc[i] = vals[cols[i]]
				} else {
					doc[i] = Null()
				}
			}
			out := append([]Value(nil), doc...)
			out = append(out, Int(id))
			rows = append(rows, out)
		}
		return names, rows, nil
	}
	err := db.scanTable(content, func(rowid int64, vals []Value) error {
		doc := make([]Value, len(names))
		for i := range names {
			if cols[i] >= 0 && cols[i] < len(vals) {
				doc[i] = vals[cols[i]]
			} else {
				doc[i] = Null()
			}
		}
		// The declared columns are the indexed text and the rowid follows, the
		// same shape as a table this engine wrote.
		out := append([]Value(nil), doc...)
		out = append(out, Int(rowid))
		rows = append(rows, out)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return names, rows, nil
}

// ftsExternalContentRelation builds the rows of an external content full text
// table whose index was written by another SQLite build: the documents are the
// rows of the content table.
func (db *DB) ftsExternalContentRelation(tab *Table, filter map[int64]bool) ([]string, [][]Value, error) {
	opts := ftsOptionsFor(tab)
	content, err := db.tableLookup(opts.content)
	if err != nil || content == nil {
		return nil, nil, fmt.Errorf("%w: %s", ErrNoTable, opts.content)
	}
	names := make([]string, len(tab.Columns))
	cols := make([]int, len(tab.Columns))
	for i, c := range tab.Columns {
		names[i] = c.Name
		cols[i] = ftsContentColumn(content, c.Name)
	}
	rowidCol, err := ftsContentRowidColumn(content, opts)
	if err != nil {
		return nil, nil, err
	}
	rowidIdx := columnIndex(content, rowidCol)
	var rows [][]Value
	err = db.scanTable(content, func(rowid int64, vals []Value) error {
		// The content rowid is the content table's rowid alias in the usual
		// case, whose stored slot is NULL, so only a real value replaces it.
		id := rowid
		if rowidIdx >= 0 && rowidIdx < len(vals) && rowidIdx != content.RowidAlias {
			switch v := vals[rowidIdx]; v.Kind {
			case KindInt:
				id = v.Int
			case KindFloat:
				id = int64(v.Float)
			case KindText:
				if n, ok := affinityInteger(string(v.Bytes)); ok {
					id = n
				}
			}
		}
		doc := make([]Value, len(names))
		for i := range names {
			if cols[i] >= 0 && cols[i] < len(vals) {
				doc[i] = vals[cols[i]]
			} else {
				doc[i] = Null()
			}
		}
		if filter != nil && !filter[id] {
			return nil
		}
		out := append([]Value(nil), doc...)
		out = append(out, doc...)
		out = append(out, Int(id))
		rows = append(rows, out)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return names, rows, nil
}
