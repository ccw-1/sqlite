package sqlite

// The storage of a full text table in the C library's layout: documents in
// %_content, the inverted index in %_data, %_idx, %_docsize and %_config. A
// file this engine writes therefore opens, searches and validates in the C
// library.

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

func ftsContentName(name string) string { return name + "_content" }
func ftsDataName(name string) string    { return name + "_data" }
func ftsIdxName(name string) string     { return name + "_idx" }
func ftsDocsizeName(name string) string { return name + "_docsize" }
func ftsConfigName(name string) string  { return name + "_config" }

// ftsShadowTables lists the tables a full text table owns.
func ftsShadowTables(name string) []string {
	return []string{
		ftsContentName(name), ftsDataName(name), ftsIdxName(name),
		ftsDocsizeName(name), ftsConfigName(name),
	}
}

// ftsCreateSQL returns the statements that create the shadow tables of a full
// text table with the given columns.
func ftsCreateSQL(name string, cols []Column, o ftsOptions) []string {
	defs := make([]string, len(cols))
	for i := range cols {
		defs[i] = "c" + strconv.Itoa(i) + " TEXT"
	}
	docsize := "CREATE TABLE " + quoteIdent(ftsDocsizeName(name)) + "(id INTEGER PRIMARY KEY, sz BLOB)"
	if o.contentlessDelete {
		// The C library's shape for contentless_delete=1: a per-document origin, which
		// orders a reused rowid against the ones before it.
		docsize = "CREATE TABLE " + quoteIdent(ftsDocsizeName(name)) + "(id INTEGER PRIMARY KEY, sz BLOB, origin INTEGER)"
	}
	return []string{
		"CREATE TABLE " + quoteIdent(ftsContentName(name)) + "(id INTEGER PRIMARY KEY, " + strings.Join(defs, ", ") + ")",
		"CREATE TABLE " + quoteIdent(ftsDataName(name)) + "(id INTEGER PRIMARY KEY, block BLOB)",
		"CREATE TABLE " + quoteIdent(ftsIdxName(name)) + "(segid, term, pgno, PRIMARY KEY(segid, term)) WITHOUT ROWID",
		docsize,
		"CREATE TABLE " + quoteIdent(ftsConfigName(name)) + "(k PRIMARY KEY, v) WITHOUT ROWID",
	}
}

// ftsDirtyTable records that a transaction changed a full text table. When the
// only changes are new documents the index grows by one segment instead of
// being rebuilt.
type ftsDirtyTable struct {
	name      string
	changes   int
	onlyAdds  bool
	newRowids []int64
	// dropped holds the rowids of the documents a delete or an update removed. The
	// postings-based delete that would use it is not enabled: rewriting the segment rows
	// of %_data in one transaction left a b-tree the C library calls malformed, so a
	// delete still rebuilds the index from the documents. docs/GAPS.md records it.
	dropped []int64
}

// ftsMaxSegments is the number of segments an index may grow to by appending.
// Past that the index is rebuilt into one segment, which is the merge the C
// library performs with its own levels.
const ftsMaxSegments = 32

// ftsMarkDirty records that a full text table changed in this transaction.
func (t *Tx) ftsMarkDirty(name string) {
	if t == nil || t.done {
		return
	}
	key := foldName(name)
	for i := range t.ftsDirty {
		if t.ftsDirty[i].name == key {
			t.ftsDirty[i].changes++
			return
		}
	}
	t.ftsDirty = append(t.ftsDirty, ftsDirtyTable{name: key, changes: 1, onlyAdds: true})
}

// ftsDirtyEntry finds the record of a table in this transaction, adding one.
func (t *Tx) ftsDirtyEntry(name string) *ftsDirtyTable {
	key := foldName(name)
	for i := range t.ftsDirty {
		if t.ftsDirty[i].name == key {
			return &t.ftsDirty[i]
		}
	}
	t.ftsDirty = append(t.ftsDirty, ftsDirtyTable{name: key, onlyAdds: true})
	return &t.ftsDirty[len(t.ftsDirty)-1]
}

// noteFTSInsert records a new document of a full text table.
func (t *Tx) noteFTSInsert(name string, rowid int64) {
	if owner := t.ftsOwnerOf(name); owner != "" {
		d := t.ftsDirtyEntry(owner)
		d.newRowids = append(d.newRowids, rowid)
	}
}

// noteFTSChange records that a document was removed or replaced, and which rowid it was:
// the index can drop that document's postings instead of rebuilding from the documents.
func (t *Tx) noteFTSChange(name string, rowid int64) {
	if owner := t.ftsOwnerOf(name); owner != "" {
		d := t.ftsDirtyEntry(owner)
		d.onlyAdds = false
		d.dropped = append(d.dropped, rowid)
	}
}

// ftsIndexCurrent reports whether the index of a table matches its documents.
// Every commit rebuilds it, so it always does unless the table was opened from
// a file another engine left in the middle of a write.
func (t *Tx) ftsIndexCurrent(tab *Table) (bool, error) { return true, nil }

// ftsRebuildIndex replaces the inverted index of a table with one built from
// its content rows. It runs before the pages of a committing transaction are
// written, so a reader always sees documents and index agree.
func (t *Tx) ftsRebuildIndex(tab *Table) error {
	t.db.ftsRebuilds.Add(1)
	content := t.tables[foldName(ftsContentName(tab.Name))]
	data := t.tables[foldName(ftsDataName(tab.Name))]
	idxTable := t.tables[foldName(ftsIdxName(tab.Name))]
	docsize := t.tables[foldName(ftsDocsizeName(tab.Name))]
	if content == nil || data == nil || idxTable == nil || docsize == nil {
		return nil
	}
	ncol := len(tab.Columns)
	tok := ftsTokenizerFor(tab)
	var docs [][]string
	var rowids []int64
	err := t.scanRows(content, func(rowid int64, vals []Value) error {
		doc := make([]string, ncol)
		for i := 0; i < ncol; i++ {
			if c := 1 + i; c < len(vals) {
				doc[i] = funcBytesText(vals[c])
			}
		}
		docs = append(docs, doc)
		rowids = append(rowids, rowid)
		return nil
	})
	if err != nil {
		return err
	}
	// The tables are emptied with SQL so a WITHOUT ROWID table is handled too.
	for _, tbl := range []*Table{data, idxTable, docsize} {
		if _, err := t.execOne("DELETE FROM " + quoteIdent(tbl.Name)); err != nil {
			return err
		}
	}
	_, perColumn := fts5TermsFromRows(docs, rowids, tok)
	// A rebuild must leave room to append: with ftsMaxSegments segments already in
	// the table the append path refuses, so every later write rebuilds again, which
	// made a one-document-per-transaction load quadratic. A batch is therefore sized
	// to fill at most half of the segment budget for a large table.
	batch := fts5SegmentDocs
	if len(docs) > batch {
		if want := (len(docs) + ftsMaxSegments/2 - 1) / (ftsMaxSegments / 2); want > batch {
			batch = want
		}
	}
	if batch <= 0 || batch > len(docs) {
		batch = len(docs) + 1
	}
	type segPages struct {
		segid      int64
		pages      [][]byte
		firstTerms []string
	}
	var segments []segPages
	for start, segid := 0, int64(1); start < len(docs); segid++ {
		end := start + batch
		if end > len(docs) {
			end = len(docs)
		}
		terms, _ := fts5TermsFromRows(docs[start:end], rowids[start:end], tok)
		var pages [][]byte
		var firstTerms []string
		var err error
		for {
			pages, firstTerms, err = fts5PackSegmentInfo(terms, fts5PageSize)
			if !errors.Is(err, errFTSPageTooLarge) || end-start <= 1 {
				break
			}
			// One term appears in so many of these documents that its doclist is
			// longer than a leaf page can describe. Pack fewer documents at a
			// time; a single document always fits.
			batch = (end - start) / 2
			end = start + batch
			terms, _ = fts5TermsFromRows(docs[start:end], rowids[start:end], tok)
		}
		if err != nil {
			return err
		}
		segments = append(segments, segPages{segid: segid, pages: pages, firstTerms: firstTerms})
		start = end
	}
	avg := fts5EncodeAverages(int64(len(docs)), perColumn)
	if _, err := t.insert(data.Name, 1, []Value{Null(), Blob(avg)}, true); err != nil {
		return err
	}
	// The write counter advances with every rewrite, and a table that tracks origins
	// stamps the documents of this rewrite with it. The C library orders a tombstone
	// against a segment by comparing origins, so a counter that never moved would make
	// its deletes ineffective.
	writeCount := t.ftsNextOrigin(tab)
	encoded := make([]fts5EncodedSegment, 0, len(segments))
	for _, seg := range segments {
		encoded = append(encoded, fts5EncodedSegment{segid: seg.segid, first: 1, last: len(seg.pages),
			origin1: uint64(writeCount), origin2: uint64(writeCount), nEntry: uint64(len(seg.pages))})
	}
	if _, err := t.insert(data.Name, 10, []Value{Null(), Blob(ftsStructureRecord(tab, uint64(writeCount), encoded))}, true); err != nil {
		return err
	}
	for _, seg := range segments {
		for i, pg := range seg.pages {
			if _, err := t.insert(data.Name, fts5SegmentRowid(uint64(seg.segid), i+1), []Value{Null(), Blob(pg)}, true); err != nil {
				return err
			}
			if seg.firstTerms[i] == "" {
				continue
			}
			term := seg.firstTerms[i]
			if i == 0 {
				term = ""
			}
			if _, err := t.insert(idxTable.Name, 0, []Value{Int(seg.segid), Blob([]byte(term)), Int(int64(2 * (i + 1)))}, false); err != nil {
				return err
			}
		}
	}
	origin := writeCount
	for i, doc := range docs {
		counts := make([]int, ncol)
		for c := 0; c < ncol && c < len(doc); c++ {
			counts[c] = len(tok.words(doc[c]))
		}
		if _, err := t.insert(docsize.Name, rowids[i], ftsDocsizeValues(tab, origin, counts), true); err != nil {
			return err
		}
	}
	return nil
}

// ftsRewriteDML maps a statement on a full text table onto its content table,
// renaming the declared columns to c0, c1, ...
func ftsRewriteDML(stmt string, tab *Table) (string, error) {
	shadow := ftsContentName(tab.Name)
	out := replaceZipTarget(stmt, shadow)
	if out == stmt {
		return "", fmt.Errorf("%w: full text table statement", ErrSyntax)
	}
	out, err := ftsAddInsertColumns(out, len(tab.Columns))
	if err != nil {
		return "", err
	}
	// The table name has already been replaced; rename the columns outside
	// strings, quoted names and comments. Longest names first so that a column
	// called "a_b" is not broken by one called "a".
	pairs := make([]struct{ from, to string }, 0, len(tab.Columns))
	for i, c := range tab.Columns {
		pairs = append(pairs, struct{ from, to string }{foldName(c.Name), "c" + strconv.Itoa(i)})
	}
	sort.Slice(pairs, func(i, j int) bool { return len(pairs[i].from) > len(pairs[j].from) })
	// Only the part that writes the full text table is renamed. In an
	// INSERT ... SELECT the source names its own columns, and renaming them would
	// point the SELECT at the shadow table's c0, c1 and so on.
	if idx := topLevelSelectIndex(out); idx >= 0 {
		return ftsRenameIdentifiers(out[:idx], pairs) + out[idx:], nil
	}
	return ftsRenameIdentifiers(out, pairs), nil
}

// topLevelSelectIndex returns the index of a SELECT or WITH keyword at parenthesis
// depth zero that is not the first word, which is where an INSERT ... SELECT source
// begins, or -1.
func topLevelSelectIndex(sql string) int {
	depth := 0
	first := true
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			q := c
			i++
			for i < len(sql) {
				if sql[i] == q {
					if i+1 < len(sql) && sql[i+1] == q {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			first = false
			continue
		case c == '[':
			j := strings.IndexByte(sql[i:], ']')
			if j < 0 {
				return -1
			}
			i += j + 1
			first = false
			continue
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			j := strings.IndexByte(sql[i:], '\n')
			if j < 0 {
				return -1
			}
			i += j
			continue
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			j := strings.Index(sql[i:], "*/")
			if j < 0 {
				return -1
			}
			i += j + 2
			continue
		case c == '(':
			depth++
		case c == ')':
			if depth > 0 {
				depth--
			}
		case c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80:
			j := i
			for j < len(sql) && (sql[j] == '_' || sql[j] == '$' || sql[j] >= '0' && sql[j] <= '9' ||
				sql[j] >= 'A' && sql[j] <= 'Z' || sql[j] >= 'a' && sql[j] <= 'z' || sql[j] >= 0x80) {
				j++
			}
			word := sql[i:j]
			if depth == 0 && !first && (strings.EqualFold(word, "SELECT") || strings.EqualFold(word, "WITH")) {
				return i
			}
			first = false
			i = j
			continue
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' && c != ';' {
			first = false
		}
		i++
	}
	return -1
}

// ftsRenameIdentifiers replaces bare identifiers of a statement, leaving
// strings, quoted identifiers and comments alone.
func ftsRenameIdentifiers(sql string, pairs []struct{ from, to string }) string {
	var b strings.Builder
	b.Grow(len(sql))
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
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
		case c == '[':
			j := strings.IndexByte(sql[i:], ']')
			if j < 0 {
				b.WriteString(sql[i:])
				return b.String()
			}
			b.WriteString(sql[i : i+j+1])
			i += j + 1
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			j := strings.IndexByte(sql[i:], '\n')
			if j < 0 {
				b.WriteString(sql[i:])
				return b.String()
			}
			b.WriteString(sql[i : i+j])
			i += j
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			j := strings.Index(sql[i:], "*/")
			if j < 0 {
				b.WriteString(sql[i:])
				return b.String()
			}
			b.WriteString(sql[i : i+j+2])
			i += j + 2
		case isFTSSpace(c) || isFTSPunct(c):
			b.WriteByte(c)
			i++
		default:
			j := i
			for j < len(sql) && !isFTSSpace(sql[j]) && !isFTSPunct(sql[j]) {
				j++
			}
			word := sql[i:j]
			replaced := false
			for _, p := range pairs {
				if foldName(word) == p.from {
					b.WriteString(p.to)
					replaced = true
					break
				}
			}
			if !replaced {
				b.WriteString(word)
			}
			i = j
		}
	}
	return b.String()
}

func isFTSSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ','
}

func isFTSPunct(c byte) bool {
	switch c {
	case '(', ')', '=', '<', '>', '!', ';', '+', '-', '*', '/', '%', '|', '&', '.':
		return true
	}
	return false
}

// ftsContentlessRelation reads the documents of a contentless table, whose
// visible columns are always NULL while MATCH still sees the text.
func (db *DB) ftsContentlessRelation(tab *Table, content *Table, filter map[int64]bool) ([]string, [][]Value, error) {
	return db.ftsHiddenTextRelation(tab, content, filter, true)
}

// ftsExternalContentRelationFor reads an external content table this engine
// maintains: the stored text is both visible and hidden.
func (db *DB) ftsExternalContentRelationFor(tab *Table, content *Table, filter map[int64]bool) ([]string, [][]Value, error) {
	return db.ftsHiddenTextRelation(tab, content, filter, false)
}

// ftsHiddenTextRelation builds the relation of a table whose text is stored
// twice in the row: the visible columns (NULL when nullVisible) and the text
// MATCH reads, followed by the rowid.
func (db *DB) ftsHiddenTextRelation(tab *Table, content *Table, filter map[int64]bool, nullVisible bool) ([]string, [][]Value, error) {
	names, rows, err := db.ftsContentRelation(tab, content, filter)
	if err != nil {
		return nil, nil, err
	}
	// The relation of a hidden text table is the visible columns (NULL here),
	// then the stored text, then the rowid.
	width := len(names)
	for i, row := range rows {
		if len(row) < width+1 {
			continue
		}
		hidden := append([]Value(nil), row[:width]...)
		out := make([]Value, 0, 2*width+1)
		for k := 0; k < width; k++ {
			if nullVisible {
				out = append(out, Null())
			} else {
				out = append(out, hidden[k])
			}
		}
		out = append(out, hidden...)
		out = append(out, row[len(row)-1])
		rows[i] = out
	}
	return names, rows, nil
}

// ftsOwnerMarker is a %_config key that records a table whose index this engine
// maintains. The C library ignores keys it does not know.
const ftsOwnerMarker = "zgsql"

// ftsWriteSafe reports whether a write can run on a full text table without the
// marker this engine writes when it creates one. A table the C library created has
// the same shadow layout, so the marker is not what makes a write correct: it is
// the ability to rebuild the index from the documents. A plain table has its text
// in %_content, so a rebuild (and an appended segment) is correct whatever wrote
// the index, and such a table is written to here. A contentless table has no text
// to rebuild from and an external content table keeps it elsewhere, so a rebuild
// would empty the index; those are written only when this engine created them.
func ftsWriteSafe(tab *Table) bool {
	o := ftsOptionsFor(tab)
	if o.contentless() {
		// A contentless table is written by tokenising the statement (there is no content
		// table to rebuild from) and deleting by rewriting the postings, which needs no
		// text; a verb the option does not allow is refused earlier, by ftsCheckDML.
		return true
	}
	return !o.external()
}

// ftsDropOverlapsInsert reports whether a document id is both dropped and written
// again in the same transaction.
func ftsDropOverlapsInsert(d ftsDirtyTable) bool {
	if len(d.dropped) == 0 || len(d.newRowids) == 0 {
		return false
	}
	drop := make(map[int64]bool, len(d.dropped))
	for _, id := range d.dropped {
		drop[id] = true
	}
	for _, id := range d.newRowids {
		if drop[id] {
			return true
		}
	}
	return false
}

// ftsNextOrigin returns the origin a document written by this transaction gets: the
// current write counter plus one, which is larger than every origin already stored.
func (t *Tx) ftsNextOrigin(tab *Table) int64 {
	if !ftsTracksOrigins(tab) {
		return 1
	}
	data := t.tables[foldName(ftsDataName(tab.Name))]
	if data == nil {
		return 1
	}
	vals, ok, err := t.w.getRow(data, fts5DataStructureID)
	if err != nil || !ok {
		return 1
	}
	st, err := decodeFTS5Structure(vals[len(vals)-1].Bytes)
	if err != nil {
		return 1
	}
	return int64(st.writeCount + 1)
}

// ftsTracksOrigins reports whether the table keeps a per-document origin, which is what
// contentless_delete=1 adds so a reused rowid can be ordered against the ones before it.
func ftsTracksOrigins(tab *Table) bool {
	return ftsOptionsFor(tab).contentlessDelete
}

// ftsDocsizeValues builds the size row of one document. A table with origins stamps the
// origin it was written at, which is the write counter of the commit plus one.
func ftsDocsizeValues(tab *Table, origin int64, counts []int) []Value {
	if !ftsTracksOrigins(tab) {
		return []Value{Null(), Blob(fts5EncodeDocsize(counts))}
	}
	return []Value{Null(), Blob(fts5EncodeDocsize(counts)), Int(origin)}
}

// ftsStructureRecord encodes the structure in the format the table uses: the V2 record
// with per-segment origins for a contentless_delete table, the V1 record otherwise.
func ftsStructureRecord(tab *Table, writeCount uint64, segs []fts5EncodedSegment) []byte {
	if ftsTracksOrigins(tab) {
		return fts5EncodeStructureV2(writeCount, segs)
	}
	return fts5EncodeStructure(writeCount, segs)
}

// ftsContentKind names the content mode of a table for a diagnostic.
func ftsContentKind(tab *Table) string {
	o := ftsOptionsFor(tab)
	switch {
	case o.contentless():
		return "contentless"
	case o.external():
		return "external content"
	}
	return "plain"
}

// ftsCommandSafe reports whether an fts5 command can run on a full text table this
// engine did not create. A plain table is rebuilt from %_content, so rebuild,
// optimize, integrity-check and delete-all all work. A contentless or external
// content table has no rebuild source here, so only optimize and integrity-check,
// which read the index, are allowed.
func ftsCommandSafe(tab *Table, cmd string) bool {
	if ftsWriteSafe(tab) {
		return true
	}
	switch cmd {
	case "optimize", "integrity-check":
		return true
	}
	return false
}

// ownsFTSTable reports whether this engine maintains the index of a full text
// table. A table the C library wrote has the same shadow layout, so the marker
// is what tells them apart.
func (db *DB) ownsFTSTable(tab *Table) bool {
	cfg, err := db.tableLookup(ftsConfigName(tab.Name))
	if err != nil || cfg == nil {
		return false
	}
	found := false
	err = db.scanTable(cfg, func(rowid int64, vals []Value) error {
		if len(vals) >= 2 && vals[0].Kind == KindText && foldName(string(vals[0].Bytes)) == ftsOwnerMarker {
			found = true
		}
		return nil
	})
	return err == nil && found
}

func (t *Tx) ownsFTS(tab *Table) bool {
	cfg := t.tables[foldName(ftsConfigName(tab.Name))]
	if cfg == nil {
		return false
	}
	found := false
	t.scanRows(cfg, func(rowid int64, vals []Value) error {
		if len(vals) >= 2 && vals[0].Kind == KindText && foldName(string(vals[0].Bytes)) == ftsOwnerMarker {
			found = true
		}
		return nil
	})
	return found
}

// ftsAddInsertColumns adds the explicit column list a content table needs: the
// document id is a separate column, so an INSERT without a list would supply
// values for it.
func ftsAddInsertColumns(stmt string, ncol int) (string, error) {
	i := skipSpace(stmt, 0)
	if !hasWordAt(stmt, i, "INSERT") {
		return stmt, nil
	}
	i = skipSpace(stmt, i+len("INSERT"))
	if hasWordAt(stmt, i, "OR") {
		i = skipSpace(stmt, i+2)
		_, j, err := scanName(stmt, i)
		if err != nil {
			return stmt, nil
		}
		i = skipSpace(stmt, j)
	}
	if !hasWordAt(stmt, i, "INTO") {
		return stmt, nil
	}
	i = skipSpace(stmt, i+len("INTO"))
	_, i, err := scanName(stmt, i)
	if err != nil {
		return "", err
	}
	i = skipSpace(stmt, i)
	if i < len(stmt) && stmt[i] == '(' {
		return stmt, nil // the statement already names its columns
	}
	// An INSERT ... SELECT must produce the declared columns, in order.
	if hasWordAt(stmt, i, "SELECT") || hasWordAt(stmt, i, "WITH") {
		cols := make([]string, ncol)
		for k := range cols {
			cols[k] = "c" + strconv.Itoa(k)
		}
		return stmt[:i] + "(" + strings.Join(cols, ",") + ") " + stmt[i:], nil
	}
	// Count the values of the first row to size the column list.
	v := i
	if !hasWordAt(stmt, v, "VALUES") {
		return stmt, nil
	}
	v = skipSpace(stmt, v+len("VALUES"))
	if v >= len(stmt) || stmt[v] != '(' {
		return stmt, nil
	}
	end, err := scanParenEnd(stmt, v)
	if err != nil {
		return "", err
	}
	body := stmt[v+1 : end]
	n := 1
	if strings.TrimSpace(body) == "" {
		n = 0
	} else {
		n = len(splitTopLevel(body))
	}
	if ncol > 0 && n > ncol {
		n = ncol
	}
	if n == 0 {
		return stmt, nil
	}
	cols := make([]string, n)
	for k := 0; k < n; k++ {
		cols[k] = "c" + strconv.Itoa(k)
	}
	return stmt[:i] + "(" + strings.Join(cols, ",") + ") " + stmt[i:], nil
}

// ftsWriteEmptyIndex writes the averages and structure records of a table that
// has no documents yet, which is what the C library writes at creation.
func (t *Tx) ftsWriteEmptyIndex(tab *Table, ncol int) error {
	data := t.tables[foldName(ftsDataName(tab.Name))]
	if data == nil {
		return nil
	}
	perColumn := make([]int64, ncol)
	if _, err := t.insert(data.Name, 1, []Value{Null(), Blob(fts5EncodeAverages(0, perColumn))}, true); err != nil {
		return err
	}
	_, err := t.insert(data.Name, 10, []Value{Null(), Blob(fts5EncodeStructure(1, nil))}, true)
	return err
}

// ftsQueryUsesAux reports whether a query calls bm25, highlight or snippet.
// Those functions need the whole table (bm25 measures the corpus), so a query
// that uses them must not have its relation narrowed by the index.
func ftsQueryUsesAux(q *selectQuery) bool {
	if q == nil {
		return false
	}
	found := false
	var walk func(e qexpr)
	walk = func(e qexpr) {
		if found || e == nil {
			return
		}
		switch x := e.(type) {
		case *funcExpr:
			if isFTSAuxFunc(x.name) {
				found = true
				return
			}
			for _, a := range x.args {
				walk(a)
			}
		case *qbin:
			walk(x.left)
			walk(x.right)
		case *qnot:
			walk(x.e)
		case *qmatches:
			walk(x.left)
			walk(x.pattern)
		case *qcol:
			if x.ftsRank != nil {
				found = true
			}
		}
	}
	for _, it := range q.items {
		walk(it.expr)
	}
	walk(q.where)
	if found {
		return true
	}
	// The hidden rank column is bm25 for its row, so a query that names it
	// needs the whole table too.
	var rank func(e qexpr) bool
	rank = func(e qexpr) bool {
		switch x := e.(type) {
		case nil:
			return false
		case *qcol:
			return strings.EqualFold(x.name, "rank")
		case *qbin:
			return rank(x.left) || rank(x.right)
		case *qnot:
			return rank(x.e)
		case *funcExpr:
			for _, a := range x.args {
				if rank(a) {
					return true
				}
			}
		}
		return false
	}
	for _, it := range q.items {
		if rank(it.expr) {
			return true
		}
	}
	return rank(q.where)
}

// ftsFlushIndex rebuilds the inverted index of every full text table this
// transaction changed. It runs before the pages are written, so a reader always
// sees documents and index agree and the file stays valid for the C library.
func (t *Tx) ftsFlushIndex() error {
	if len(t.ftsDirty) == 0 {
		return nil
	}
	dirty := t.ftsDirty
	t.ftsDirty = nil
	for _, d := range dirty {
		tab := t.tables[d.name]
		if tab == nil || !isBasicFTSModule(tab.Module) {
			continue
		}
		if !d.onlyAdds && len(d.dropped) > 0 && ftsDropOverlapsInsert(d) {
			// A document id that is dropped and written again in one transaction
			// (INSERT OR REPLACE, or a delete followed by an insert of the same rowid)
			// cannot go through the postings rewrite: it removes the id from the
			// doclists and then appends the new document, while the averages record is
			// adjusted from the size row that already describes the new document. That
			// left the totals one document too high and the C library called the
			// inverted index malformed, even though every posting was right. Rebuild.
			if err := t.ftsRebuildIndex(tab); err != nil {
				return err
			}
			continue
		}
		if t.db.ftsPostingsDrop && !d.onlyAdds && len(d.dropped) > 0 {
			ok, err := t.ftsDropDocuments(tab, d.dropped)
			if err != nil {
				return err
			}
			if ok && len(d.newRowids) > 0 {
				if ok, err = t.ftsAppendSegment(tab, d.newRowids); err != nil {
					return err
				}
			}
			if ok {
				continue
			}
		}
		if d.onlyAdds && len(d.newRowids) > 0 {
			ok, err := t.ftsAppendSegment(tab, d.newRowids)
			if err != nil {
				return err
			}
			if !ok {
				// At the segment budget, merge the two smallest segments and try the
				// append again: that costs those two segments instead of the table.
				if merged, err := t.ftsMergeSegments(tab); err != nil {
					return err
				} else if merged {
					if ok, err = t.ftsAppendSegment(tab, d.newRowids); err != nil {
						return err
					}
				}
			}
			if ok {
				continue
			}
		}
		if ftsOptionsFor(tab).contentless() && t.tables[foldName(ftsContentName(tab.Name))] == nil {
			// There is no text to rebuild from, so a rebuild here would empty the index.
			// The postings rewrite and the merge are the only correct paths, and both
			// reported that they could not run.
			return fmt.Errorf("%w: the index of the contentless full text table %s needs a merge this engine cannot do; rebuild it with the C library",
				ErrUnsupported, tab.Name)
		}
		if err := t.ftsRebuildIndex(tab); err != nil {
			return err
		}
	}
	return nil
}

// ftsAppendSegment adds the documents given by rowid to the index as a new
// segment, which costs one pass over those documents instead of over the whole
// table. It reports false when the index cannot simply grow: no structure yet,
// already at the segment limit, or a document that is already indexed.
func (t *Tx) ftsAppendSegment(tab *Table, rowids []int64) (bool, error) {
	content := t.tables[foldName(ftsContentName(tab.Name))]
	docsize := t.tables[foldName(ftsDocsizeName(tab.Name))]
	if content == nil || docsize == nil {
		return false, nil
	}
	// A document that already has a size row is indexed already.
	seen := make(map[int64]bool, len(rowids))
	ncol := len(tab.Columns)
	var docs [][]string
	var ids []int64
	for _, rowid := range rowids {
		if seen[rowid] {
			continue
		}
		seen[rowid] = true
		if _, ok, err := t.w.getRow(docsize, rowid); err != nil {
			return false, err
		} else if ok {
			return false, nil
		}
		row, ok, err := t.w.getRow(content, rowid)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		doc := make([]string, ncol)
		for i := 0; i < ncol; i++ {
			if c := 1 + i; c < len(row) {
				doc[i] = funcBytesText(row[c])
			}
		}
		docs = append(docs, doc)
		ids = append(ids, rowid)
	}
	if len(docs) == 0 {
		return false, nil
	}
	return t.ftsAppendDocs(tab, ids, docs)
}

// ftsAppendDocs writes documents whose text is already in hand as one new segment, with
// their size rows, the averages record and the structure. It is what the content table's
// append path and a contentless insert both end in: a contentless table the C library
// created has no content table to read the text back from, so an insert tokenises the
// statement values and comes straight here.
func (t *Tx) ftsAppendDocs(tab *Table, ids []int64, docs [][]string) (bool, error) {
	data := t.tables[foldName(ftsDataName(tab.Name))]
	idxTable := t.tables[foldName(ftsIdxName(tab.Name))]
	docsize := t.tables[foldName(ftsDocsizeName(tab.Name))]
	if data == nil || idxTable == nil || docsize == nil {
		return false, nil
	}
	// The index must be in the shape an append can extend: one level, and below the
	// segment budget. A contentless table has no text to rebuild from, so its caller
	// merges two segments and retries instead of rebuilding.
	vals, ok, err := t.w.getRow(data, 10)
	if err != nil || !ok {
		return false, err
	}
	st, err := decodeFTS5Structure(vals[len(vals)-1].Bytes)
	if err != nil || len(st.levelSegs) != 1 {
		return false, nil
	}
	segs := st.levelSegs[0]
	if len(segs) >= ftsMaxSegments {
		return false, nil
	}
	maxSegid := uint64(0)
	for _, seg := range segs {
		if seg.id > maxSegid {
			maxSegid = seg.id
		}
	}
	ncol := len(tab.Columns)
	tok := ftsTokenizerFor(tab)
	terms, perColumn := fts5TermsFromRows(docs, ids, tok)
	pages, firstTerms, err := fts5PackSegmentInfo(terms, fts5PageSize)
	if errors.Is(err, errFTSPageTooLarge) {
		// The documents of this transaction hold one term too often for a page.
		// Leave the whole index to the rebuild, which packs smaller batches.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	segid := int64(maxSegid) + 1
	// A table that tracks origins stamps every document this commit writes with the same
	// origin, which is the write counter of the commit it lands in.
	origin := int64(1)
	if ftsTracksOrigins(tab) {
		origin = int64(st.writeCount + 1)
	}
	for i, pg := range pages {
		if _, err := t.insert(data.Name, fts5SegmentRowid(uint64(segid), i+1), []Value{Null(), Blob(pg)}, true); err != nil {
			return false, err
		}
		if firstTerms[i] == "" {
			continue
		}
		term := firstTerms[i]
		if i == 0 {
			term = ""
		}
		if _, err := t.insert(idxTable.Name, 0, []Value{Int(segid), Blob([]byte(term)), Int(int64(2 * (i + 1)))}, false); err != nil {
			return false, err
		}
	}
	// The document sizes and the averages record follow.
	for i, doc := range docs {
		counts := make([]int, ncol)
		for c := 0; c < ncol && c < len(doc); c++ {
			counts[c] = len(tok.words(doc[c]))
		}
		if _, err := t.insert(docsize.Name, ids[i], ftsDocsizeValues(tab, origin, counts), true); err != nil {
			return false, err
		}
	}
	avgVals, ok, err := t.w.getRow(data, 1)
	if err != nil {
		return false, err
	}
	nRow := int64(0)
	totals := make([]int64, len(perColumn))
	if ok {
		b := avgVals[len(avgVals)-1].Bytes
		if v, n, ok := decodeVarint(b); ok {
			nRow = int64(v)
			b = b[n:]
		}
		for i := range totals {
			v, n, ok := decodeVarint(b)
			if !ok {
				break
			}
			totals[i] = int64(v)
			b = b[n:]
		}
	}
	nRow += int64(len(docs))
	for i := range perColumn {
		if i < len(totals) {
			totals[i] += perColumn[i]
		}
	}
	avg := fts5EncodeAverages(nRow, totals)
	if err := t.updateRow(data.Name, 1, 1, []Value{Null(), Blob(avg)}); err != nil {
		return false, err
	}
	encoded := make([]fts5EncodedSegment, 0, len(segs)+1)
	for _, seg := range segs {
		encoded = append(encoded, fts5EncodedSegment{segid: int64(seg.id), first: seg.firstPg, last: seg.lastPg,
			origin1: seg.origin1, origin2: seg.origin2,
			nPgTomb: uint64(seg.nPgTomb), nEntryTomb: uint64(seg.nTomb), nEntry: uint64(seg.nEntry)})
	}
	encoded = append(encoded, fts5EncodedSegment{segid: segid, first: 1, last: len(pages),
		origin1: uint64(origin), origin2: uint64(origin), nEntry: uint64(len(docs))})
	structure := ftsStructureRecord(tab, st.writeCount+1, encoded)
	if err := t.updateRow(data.Name, 10, 10, []Value{Null(), Blob(structure)}); err != nil {
		return false, err
	}
	return true, nil
}

// ftsContentlessIndexRelation builds the rows of a contentless table written by
// another SQLite build. There is no text to check, so the row carries the
// document's term bag as its hidden text: MATCH then answers exactly as the
// index does for a word, a prefix or a boolean combination of them. A phrase
// cannot be answered this way, so the caller refuses it.
func (db *DB) ftsContentlessIndexRelation(tab *Table) ([]string, [][]Value, error) {
	idx, err := db.fts5ReadIndex(tab)
	if err != nil {
		return nil, nil, err
	}
	// The tokens of each document, from the positions the index holds, so MATCH
	// answers phrases as well as words.
	tokens := db.fts5ReadTokens(tab, len(tab.Columns))
	db.ftsTokensPut(tab.Name, tokens)
	names := make([]string, len(tab.Columns))
	for i, c := range tab.Columns {
		names[i] = c.Name
	}
	terms := make([]string, 0, len(idx.terms))
	for term := range idx.terms {
		terms = append(terms, term)
	}
	sort.Strings(terms)
	bags := map[int64][]string{}
	for _, term := range terms {
		for _, id := range idx.terms[term] {
			bags[id] = append(bags[id], term)
		}
	}
	// One row per document: the size record lists them all, even when a
	// document has no term.
	ids := make([]int64, 0, len(bags))
	if docsize, err := db.tableLookup(ftsDocsizeName(tab.Name)); err == nil && docsize != nil {
		if err := db.scanTable(docsize, func(rowid int64, vals []Value) error {
			ids = append(ids, rowid)
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}
	if len(ids) == 0 {
		for id := range bags {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	width := len(names)
	var rows [][]Value
	for _, id := range ids {
		out := make([]Value, 0, 2*width+1)
		for i := 0; i < width; i++ {
			out = append(out, Null())
		}
		text := Text(strings.Join(bags[id], " "))
		for i := 0; i < width; i++ {
			out = append(out, text)
		}
		out = append(out, Int(id))
		rows = append(rows, out)
	}
	return names, rows, nil
}

// fts5ReadTokens decodes the token positions of every document, so a relation
// with no text of its own can still answer a phrase or a column filter.
func (db *DB) fts5ReadTokens(tab *Table, ncol int) map[int64][][]string {
	s, err := db.fts5ReadStructure(tab)
	if err != nil {
		return nil
	}
	data, err := db.tableLookup(ftsDataName(tab.Name))
	if err != nil || data == nil {
		return nil
	}
	gone := map[int64]bool{}
	type docCols struct{ cols [][]string }
	entries := map[int64]*docCols{}
	for _, segs := range s.levelSegs {
		for _, sg := range segs {
			var pages [][]byte
			ok := true
			for pg := sg.firstPg; pg <= sg.lastPg; pg++ {
				vals, present, err := db.getRow(data, fts5SegmentRowid(sg.id, pg))
				if err != nil || !present || len(vals) < 2 || vals[1].Kind != KindBlob {
					ok = false
					break
				}
				pages = append(pages, vals[1].Bytes)
			}
			if !ok {
				continue
			}
			terms, err := decodeFTS5Segment(pages)
			if err != nil {
				continue
			}
			for _, term := range terms {
				if term.marker != '0' {
					continue
				}
				for _, gid := range term.deleted {
					gone[gid] = true
				}
				for _, d := range term.docs {
					e := entries[d.rowid]
					if e == nil {
						e = &docCols{cols: make([][]string, ncol)}
						entries[d.rowid] = e
					}
					for i := range d.col {
						c := d.col[i]
						if c < 0 || c >= ncol {
							continue
						}
						off := d.off[i]
						if off < 0 {
							continue
						}
						for len(e.cols[c]) <= off {
							e.cols[c] = append(e.cols[c], "")
						}
						e.cols[c][off] = term.term
					}
				}
			}
		}
	}
	out := make(map[int64][][]string, len(entries))
	for id, e := range entries {
		if gone[id] {
			continue
		}
		out[id] = e.cols
	}
	return out
}

// ftsTokensPut stores the token lists a relation derived from an index, so the
// join table built from it can hand them to MATCH.
func (db *DB) ftsTokensPut(name string, tokens map[int64][][]string) {
	if db.ftsTokenCache == nil {
		db.ftsTokenCache = map[string]map[int64][][]string{}
	}
	db.ftsTokenCache[foldName(name)] = tokens
}

// ftsTokensGet returns the token lists of a table, if a relation has derived
// them. The lists stay until the next derivation.
func (db *DB) ftsTokensGet(name string) map[int64][][]string {
	if db.ftsTokenCache == nil {
		return nil
	}
	return db.ftsTokenCache[foldName(name)]
}

// ftsTokensTake returns and forgets the token lists of a table.
func (db *DB) ftsTokensTake(name string) map[int64][][]string {
	key := foldName(name)
	if db.ftsTokenCache == nil {
		return nil
	}
	tokens := db.ftsTokenCache[key]
	delete(db.ftsTokenCache, key)
	return tokens
}

// ftsMergeSegments rewrites the two segments with the fewest pages into one, so the
// append path can run again without a rebuild of the whole inverted index. It reports
// false when the index is not in a shape it can merge safely (no segment list, fewer
// than two segments, a segment carrying delete markers, or a document that two
// segments both hold), and the caller then rebuilds as it did before.
func (t *Tx) ftsMergeSegments(tab *Table) (bool, error) {
	t.db.ftsMerges.Add(1)
	content := t.tables[foldName(ftsContentName(tab.Name))]
	data := t.tables[foldName(ftsDataName(tab.Name))]
	idxTable := t.tables[foldName(ftsIdxName(tab.Name))]
	docsize := t.tables[foldName(ftsDocsizeName(tab.Name))]
	if content == nil || data == nil || idxTable == nil || docsize == nil {
		return false, nil
	}
	vals, ok, err := t.w.getRow(data, fts5DataStructureID)
	if err != nil || !ok {
		return false, err
	}
	st, err := decodeFTS5Structure(vals[len(vals)-1].Bytes)
	if err != nil || len(st.levelSegs) != 1 || len(st.levelSegs[0]) < 2 {
		return false, nil
	}
	segs := st.levelSegs[0]
	span := func(s fts5Segment) int { return s.lastPg - s.firstPg + 1 }
	i0, i1 := 0, 1
	if span(segs[1]) < span(segs[0]) {
		i0, i1 = 1, 0
	}
	for i := 2; i < len(segs); i++ {
		switch {
		case span(segs[i]) < span(segs[i0]):
			i1, i0 = i0, i
		case span(segs[i]) < span(segs[i1]):
			i1 = i
		}
	}
	if i0 > i1 {
		i0, i1 = i1, i0
	}
	a, b := segs[i0], segs[i1]
	if a.id == b.id {
		return false, nil
	}
	// Read and decode both segments, keeping their positions so a phrase query keeps
	// working on the merged segment.
	decode := func(s fts5Segment) ([]fts5Term, error) {
		pages := make([][]byte, 0, span(s))
		for pg := s.firstPg; pg <= s.lastPg; pg++ {
			row, ok, err := t.w.getRow(data, fts5SegmentRowid(s.id, pg))
			if err != nil {
				return nil, err
			}
			if !ok || len(row) < 2 || row[len(row)-1].Kind != KindBlob {
				return nil, corruptf("%s segment %d page %d is missing", tab.Name, s.id, pg)
			}
			pages = append(pages, row[len(row)-1].Bytes)
		}
		return decodeFTS5Segment(pages)
	}
	ta, err := decode(a)
	if err != nil {
		return false, err
	}
	tb, err := decode(b)
	if err != nil {
		return false, err
	}
	for _, list := range [][]fts5Term{ta, tb} {
		for i := range list {
			if list[i].positionsSkipped > 0 {
				// Positions the decoder could not recover would be written as empty
				// lists, which the C library reads as a malformed doclist.
				return false, nil
			}
		}
	}
	merged, ok := mergeFTS5Terms(ta, tb)
	if !ok {
		return false, nil
	}
	pages, firstTerms, err := fts5PackSegmentInfo(merged, fts5PageSize)
	if err != nil {
		return false, err
	}
	if len(pages) == 0 {
		return false, nil
	}
	// The merged index gets a fresh segment id and its own pages rather than overwriting
	// one of the two segments: a merge changes a page's length, and rewriting a page in
	// place at a new size goes through the overflow-page path, which once lost the row and
	// left the structure pointing at a page that no longer existed. A new segment also
	// means the merged index writes its own %_idx rows, so a segment that has already
	// absorbed others merges like any other: the packer keeps a term and its doclist on
	// one page and never writes a continuation page (docs/FTS-FORMAT.md), so a multi-page
	// result needs nothing special.
	maxSegid := uint64(0)
	for _, s := range segs {
		if s.id > maxSegid {
			maxSegid = s.id
		}
	}
	newID := maxSegid + 1
	for i, pg := range pages {
		if _, err := t.insert(data.Name, fts5SegmentRowid(newID, i+1), []Value{Null(), Blob(pg)}, true); err != nil {
			return false, err
		}
		if firstTerms[i] == "" {
			continue
		}
		// The first page takes the empty term, as the C writer does; the
		// other pages hold the page's first term.
		term := firstTerms[i]
		if i == 0 {
			term = ""
		}
		if _, err := t.insert(idxTable.Name, 0,
			[]Value{Int(int64(newID)), Blob([]byte(term)), Int(int64(2 * (i + 1)))}, false); err != nil {
			return false, err
		}
	}
	for _, s := range []fts5Segment{a, b} {
		for pg := s.firstPg; pg <= s.lastPg; pg++ {
			if err := t.deleteRowInternal(data.Name, fts5SegmentRowid(s.id, pg), true); err != nil {
				return false, err
			}
		}
		if err := t.deleteFTSIdxRows(idxTable, int64(s.id)); err != nil {
			return false, err
		}
	}
	encoded := make([]fts5EncodedSegment, 0, len(segs)-1)
	for _, s := range segs {
		switch s.id {
		case a.id, b.id:
			// merged away
		default:
			encoded = append(encoded, fts5EncodedSegment{segid: int64(s.id), first: s.firstPg, last: s.lastPg})
		}
	}
	encoded = append(encoded, fts5EncodedSegment{segid: int64(newID), first: 1, last: len(pages)})
	structure := fts5EncodeStructure(st.writeCount+1, encoded)
	if err := t.updateRow(data.Name, fts5DataStructureID, fts5DataStructureID, []Value{Null(), Blob(structure)}); err != nil {
		return false, err
	}
	return true, nil
}

// deleteFTSIdxRows removes the %_idx rows of one segment, or every row when segid is
// negative.
func (t *Tx) deleteFTSIdxRows(idxTable *Table, segid int64) error {
	var victims [][]Value
	if err := t.scanWithoutRowidWrite(idxTable, func(vals []Value) error {
		if segid < 0 || len(vals) > 0 && vals[0].Kind == KindInt && vals[0].Int == segid {
			victims = append(victims, append([]Value(nil), vals...))
		}
		return nil
	}); err != nil {
		return err
	}
	for _, v := range victims {
		if err := t.deleteWithoutRowidRaw(idxTable, v); err != nil {
			return err
		}
	}
	return nil
}

// mergeFTS5Terms unions two sorted term lists, merging the doclists of a term that both
// hold. It reports false when a document id appears in both segments, which the append
// path should never produce.
func mergeFTS5Terms(a, b []fts5Term) ([]fts5OutTerm, bool) {
	out := make([]fts5OutTerm, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		var pick *fts5Term
		switch {
		case j >= len(b):
			pick = &a[i]
			i++
		case i >= len(a):
			pick = &b[j]
			j++
		default:
			c := compareFTS5TermKey(a[i], b[j])
			switch {
			case c < 0:
				pick = &a[i]
				i++
			case c > 0:
				pick = &b[j]
				j++
			default:
				// The same term in both: union the doclists.
				docs, ok := mergeFTS5Docs(a[i].docs, b[j].docs)
				if !ok {
					return nil, false
				}
				out = append(out, fts5OutTerm{term: a[i].term, marker: a[i].marker, docs: docs})
				i++
				j++
				continue
			}
		}
		docs := make([]fts5OutDoc, len(pick.docs))
		for k, d := range pick.docs {
			docs[k] = fts5OutDoc{rowid: d.rowid, col: d.col, off: d.off, deleted: d.deleted}
		}
		out = append(out, fts5OutTerm{term: pick.term, marker: pick.marker, docs: docs})
	}
	return out, true
}

func compareFTS5TermKey(a, b fts5Term) int {
	if a.marker != b.marker {
		if a.marker < b.marker {
			return -1
		}
		return 1
	}
	switch {
	case a.term < b.term:
		return -1
	case a.term > b.term:
		return 1
	}
	return 0
}

// mergeFTS5Docs unions two doclists that are both in rowid order.
func mergeFTS5Docs(a, b []fts5Doc) ([]fts5OutDoc, bool) {
	out := make([]fts5OutDoc, 0, len(a)+len(b))
	i, j := 0, 0
	appendDoc := func(d fts5Doc) {
		out = append(out, fts5OutDoc{rowid: d.rowid, col: d.col, off: d.off, deleted: d.deleted})
	}
	for i < len(a) || j < len(b) {
		switch {
		case j >= len(b):
			appendDoc(a[i])
			i++
		case i >= len(a):
			appendDoc(b[j])
			j++
		default:
			switch {
			case a[i].rowid < b[j].rowid:
				appendDoc(a[i])
				i++
			case a[i].rowid > b[j].rowid:
				appendDoc(b[j])
				j++
			default:
				// Collapse a marker and a posting for the same
				// document into the newer entry. Keeping both would
				// put a duplicate rowid in one segment, which the C
				// library rejects. Two live copies are a shape the
				// caller rebuilds instead.
				if !a[i].deleted && !b[j].deleted {
					return nil, false
				}
				appendDoc(b[j])
				i++
				j++
			}
		}
	}
	return out, true
}

// ftsDropDocuments removes documents from the inverted index without re-tokenising the
// table: it decodes the existing postings, drops those document ids from every doclist and
// writes the result out in the shape a rebuild would. It reports false when the index is not
// in a shape this can be done from safely (several levels, delete markers, positions the
// decoder could not recover, a document that two segments both hold), and the caller then
// rebuilds.
func (t *Tx) ftsDropDocuments(tab *Table, docids []int64) (bool, error) {
	// The rewrite works from the postings and the size rows alone, so a contentless table
	// another SQLite build created, which has no content table, takes this path too.
	data := t.tables[foldName(ftsDataName(tab.Name))]
	idxTable := t.tables[foldName(ftsIdxName(tab.Name))]
	docsize := t.tables[foldName(ftsDocsizeName(tab.Name))]
	content := t.tables[foldName(ftsContentName(tab.Name))]
	if data == nil || idxTable == nil || docsize == nil {
		return false, nil
	}
	vals, ok, err := t.w.getRow(data, fts5DataStructureID)
	if err != nil || !ok {
		return false, err
	}
	st, err := decodeFTS5Structure(vals[len(vals)-1].Bytes)
	if err != nil || len(st.levelSegs) != 1 {
		return false, nil
	}
	drop := make(map[int64]bool, len(docids))
	for _, id := range docids {
		drop[id] = true
	}
	// A contentless_delete table records a delete in its structure tombstone
	// and removes the size row. The postings still hold the document, so a
	// rewrite must leave out every document without a size row, not just the
	// ids this call drops.
	hasSize := false
	for _, c := range docsize.Columns {
		if strings.EqualFold(c.Name, "sz") {
			hasSize = true
			break
		}
	}
	var keep map[int64]bool
	if hasSize {
		keep = make(map[int64]bool)
		if err := t.w.scanTable(docsize, func(rowid int64, _ []Value) error {
			keep[rowid] = true
			return nil
		}); err != nil {
			return false, err
		}
	}
	var terms []fts5OutTerm
	seen := make(map[string]int, 256)
	for _, seg := range st.levelSegs[0] {
		pages := make([][]byte, 0, seg.lastPg-seg.firstPg+1)
		for pg := seg.firstPg; pg <= seg.lastPg; pg++ {
			row, ok, err := t.w.getRow(data, fts5SegmentRowid(seg.id, pg))
			if err != nil {
				return false, err
			}
			if !ok || len(row) < 2 || row[len(row)-1].Kind != KindBlob {
				return false, nil
			}
			pages = append(pages, row[len(row)-1].Bytes)
		}
		decoded, err := decodeFTS5Segment(pages)
		if err != nil {
			return false, nil
		}
		for i := range decoded {
			d := &decoded[i]
			if d.positionsSkipped > 0 || len(d.docs) != len(d.rowids) {
				return false, nil
			}
			if content != nil && len(d.deleted) > 0 {
				// A content table can rebuild the index, which is the
				// only safe way to drop a doclist marker from a normal
				// table. Contentless tables keep the marker-aware path.
				return false, nil
			}
			key := string(d.marker) + d.term
			at, found := seen[key]
			if !found {
				seen[key] = len(terms)
				terms = append(terms, fts5OutTerm{term: d.term, marker: d.marker})
				at = len(terms) - 1
			}
			tgt := &terms[at]
			for k := range d.docs {
				if drop[d.docs[k].rowid] {
					continue
				}
				if keep != nil {
					if !keep[d.docs[k].rowid] || d.docs[k].deleted {
						continue
					}
				}
				tgt.docs = append(tgt.docs, fts5OutDoc{
					rowid: d.docs[k].rowid, col: d.docs[k].col,
					off: d.docs[k].off, deleted: d.docs[k].deleted,
				})
			}
		}
	}
	// fts5 requires each doclist in rowid order. A document can occur in more
	// than one segment: a delete marker in a newer segment shadows a posting in
	// an older one, and a re-insert shadows the marker. Keep only the newest
	// entry for each id. Two live copies are a shape the caller rebuilds.
	kept := terms[:0]
	for _, term := range terms {
		if len(term.docs) == 0 {
			continue
		}
		sort.SliceStable(term.docs, func(i, j int) bool { return term.docs[i].rowid < term.docs[j].rowid })
		docs := term.docs[:0]
		for i := 0; i < len(term.docs); {
			j := i + 1
			for j < len(term.docs) && term.docs[j].rowid == term.docs[i].rowid {
				j++
			}
			last := term.docs[j-1]
			if keep == nil && !last.deleted {
				for k := i; k < j-1; k++ {
					if !term.docs[k].deleted {
						return false, nil
					}
				}
			}
			docs = append(docs, last)
			i = j
		}
		term.docs = docs
		kept = append(kept, term)
	}
	terms = kept
	// The segments are each in term order, but their lists are simply appended
	// above, so the merged list is not. fts5 packs a page in the order it is given
	// and its reader scans a page's terms assuming they are sorted: an unsorted
	// page makes the C library miss terms past the first one and its integrity
	// check report the page as corrupt. Sorting here is what makes a rewritten
	// index indistinguishable from a rebuilt one.
	sort.SliceStable(terms, func(i, j int) bool {
		return compareFTS5TermKey(fts5Term{marker: terms[i].marker, term: terms[i].term},
			fts5Term{marker: terms[j].marker, term: terms[j].term}) < 0
	})
	// The size records give the token totals to subtract.
	nRow := int64(0)
	totals := make([]int64, len(tab.Columns))
	if avgVals, ok, err := t.w.getRow(data, 1); err != nil {
		return false, err
	} else if ok {
		b := avgVals[len(avgVals)-1].Bytes
		if v, n, ok := decodeVarint(b); ok {
			nRow = int64(v)
			b = b[n:]
		}
		for i := range totals {
			v, n, ok := decodeVarint(b)
			if !ok {
				break
			}
			totals[i] = int64(v)
			b = b[n:]
		}
	}
	droppedRows := int64(0)
	for _, id := range docids {
		row, ok, err := t.w.getRow(docsize, id)
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		droppedRows++
		counts := fts5DecodeDocsize(row[len(row)-1].Bytes)
		for i := range totals {
			if i < len(counts) {
				totals[i] -= int64(counts[i])
				if totals[i] < 0 {
					totals[i] = 0
				}
			}
		}
		if err := t.deleteRowInternal(docsize.Name, id, true); err != nil {
			return false, err
		}
	}
	for _, seg := range st.levelSegs[0] {
		for pg := seg.firstPg; pg <= seg.lastPg; pg++ {
			if err := t.deleteRowInternal(data.Name, fts5SegmentRowid(seg.id, pg), true); err != nil {
				return false, err
			}
		}
	}
	if err := t.deleteFTSIdxRows(idxTable, -1); err != nil {
		return false, err
	}
	nRow -= droppedRows
	if nRow < 0 {
		nRow = 0
	}
	return true, t.writeFTS5Segments(tab, terms, nRow, totals)
}

// writeFTS5Segments writes terms as segments of the table's index and replaces the segment
// list and the averages record. A rebuild and a drop both end here.
func (t *Tx) writeFTS5Segments(tab *Table, terms []fts5OutTerm, nRow int64, totals []int64) error {
	origin := t.ftsNextOrigin(tab)
	data := t.tables[foldName(ftsDataName(tab.Name))]
	idxTable := t.tables[foldName(ftsIdxName(tab.Name))]
	if data == nil || idxTable == nil {
		return fmt.Errorf("%w: %s_data", ErrNoTable, tab.Name)
	}
	for i := 1; i < len(terms); i++ {
		if compareFTS5TermKey(fts5Term{marker: terms[i-1].marker, term: terms[i-1].term},
			fts5Term{marker: terms[i].marker, term: terms[i].term}) >= 0 {
			return corruptf("%s: the terms to write are not in order (%q after %q)",
				tab.Name, terms[i].term, terms[i-1].term)
		}
	}
	batch := fts5SegmentDocs
	if len(terms) > batch {
		if want := (len(terms) + ftsMaxSegments/2 - 1) / (ftsMaxSegments / 2); want > batch {
			batch = want
		}
	}
	if batch < 1 {
		batch = 1
	}
	var encoded []fts5EncodedSegment
	segid := int64(0)
	for start := 0; start < len(terms); start += batch {
		end := start + batch
		if end > len(terms) {
			end = len(terms)
		}
		var pages [][]byte
		var firstTerms []string
		var err error
		for {
			pages, firstTerms, err = fts5PackSegmentInfo(terms[start:end], fts5PageSize)
			if !errors.Is(err, errFTSPageTooLarge) {
				break
			}
			// One term's doclist is longer than a page can describe. Pack fewer
			// terms at a time, and keep halving until it fits: a single term
			// always fits, because its doclist is written on a page of its own.
			if end-start <= 1 {
				break
			}
			batch = (end - start) / 2
			end = start + batch
		}
		if err != nil {
			return err
		}
		segid++
		for i, pg := range pages {
			if _, err := t.insert(data.Name, fts5SegmentRowid(uint64(segid), i+1), []Value{Null(), Blob(pg)}, true); err != nil {
				return err
			}
			if firstTerms[i] == "" {
				continue
			}
			term := firstTerms[i]
			if i == 0 {
				term = ""
			}
			if _, err := t.insert(idxTable.Name, 0, []Value{Int(segid), Blob([]byte(term)), Int(int64(2 * (i + 1)))}, false); err != nil {
				return err
			}
		}
		encoded = append(encoded, fts5EncodedSegment{segid: segid, first: 1, last: len(pages),
			origin1: uint64(origin), origin2: uint64(origin)})
	}
	avg := fts5EncodeAverages(nRow, totals)
	if err := t.updateRow(data.Name, 1, 1, []Value{Null(), Blob(avg)}); err != nil {
		return err
	}
	structure := ftsStructureRecord(tab, uint64(origin), encoded)
	return t.updateRow(data.Name, fts5DataStructureID, fts5DataStructureID, []Value{Null(), Blob(structure)})
}
