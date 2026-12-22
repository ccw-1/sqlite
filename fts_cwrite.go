package sqlite

// Writing a whole full text index in the layout the C library reads: the
// structure record, the averages record, per document sizes, the term index and
// the segment pages. fts_index_encode.go writes the pages themselves.

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// fts5SegmentDocs is how many documents one segment of a written index holds.
var fts5SegmentDocs = 500

// fts5EncodedSegment is one segment of an index: its id, the page range it occupies and,
// for a contentless_delete=1 table, the origin range of its documents and its entry and
// tombstone counts.
type fts5EncodedSegment struct {
	segid       int64
	first, last int
	origin1     uint64
	origin2     uint64
	nPgTomb     uint64
	nEntryTomb  uint64
	nEntry      uint64
}

// fts5EncodeStructure writes the V1 structure record: one level holding the
// given segments.
// fts5EncodeStructureV2 writes the V2 structure record, which is what a
// contentless_delete=1 table uses: after the configuration cookie comes the four byte
// marker 0xFF 0x00 0x00 0x01, then the same counts, and each segment carries its origin
// range, its tombstone page and entry counts and its entry count.
func fts5EncodeStructureV2(writeCount uint64, segs []fts5EncodedSegment) []byte {
	out := []byte{0, 0, 0, 0}
	out = append(out, 0xFF, 0x00, 0x00, 0x01)
	out = appendVarint(out, 1)
	out = appendVarint(out, uint64(len(segs)))
	out = appendVarint(out, writeCount)
	out = appendVarint(out, 0)
	out = appendVarint(out, uint64(len(segs)))
	for _, seg := range segs {
		out = appendVarint(out, uint64(seg.segid))
		out = appendVarint(out, uint64(seg.first))
		out = appendVarint(out, uint64(seg.last))
		out = appendVarint(out, seg.origin1)
		out = appendVarint(out, seg.origin2)
		out = appendVarint(out, seg.nPgTomb)
		out = appendVarint(out, seg.nEntryTomb)
		out = appendVarint(out, seg.nEntry)
	}
	return out
}

func fts5EncodeStructure(writeCount uint64, segs []fts5EncodedSegment) []byte {
	out := []byte{0, 0, 0, 0}  // configuration cookie
	out = appendVarint(out, 1) // levels
	out = appendVarint(out, uint64(len(segs)))
	out = appendVarint(out, writeCount)
	out = appendVarint(out, 0) // merges pending at this level
	out = appendVarint(out, uint64(len(segs)))
	for _, seg := range segs {
		out = appendVarint(out, uint64(seg.segid))
		out = appendVarint(out, uint64(seg.first))
		out = appendVarint(out, uint64(seg.last))
	}
	return out
}

// fts5EncodeAverages writes the averages record: the document count followed by
// the total token count of each column.
func fts5EncodeAverages(nRow int64, perColumn []int64) []byte {
	out := appendVarint(nil, uint64(nRow))
	for _, n := range perColumn {
		out = appendVarint(out, uint64(n))
	}
	return out
}

// fts5EncodeDocsize writes one document's per column token counts.
// fts5DecodeDocsize reads the per column token counts a document's size record holds.
func fts5DecodeDocsize(b []byte) []int {
	var out []int
	for {
		v, n, ok := decodeVarint(b)
		if !ok || n <= 0 {
			return out
		}
		out = append(out, int(v))
		b = b[n:]
	}
}

func fts5EncodeDocsize(counts []int) []byte {
	var out []byte
	for _, n := range counts {
		out = appendVarint(out, uint64(n))
	}
	return out
}

// fts5TermsFromDocs turns documents into the sorted term list with the token
// positions the encoder writes. docs[i] holds one string per column and its
// rowid is i+1.
func fts5TermsFromDocs(docs [][]string, tok *ftsTokenizer) ([]fts5OutTerm, []int64) {
	rowids := make([]int64, len(docs))
	for i := range rowids {
		rowids[i] = int64(i + 1)
	}
	return fts5TermsFromRows(docs, rowids, tok)
}

// fts5TermsFromRows is fts5TermsFromDocs with the document ids given.
func fts5TermsFromRows(docs [][]string, rowids []int64, tok *ftsTokenizer) ([]fts5OutTerm, []int64) {
	if tok == nil {
		tok = ftsDefaultTokenizer()
	}
	byTerm := make(map[string][]fts5OutDoc, 64)
	perColumn := make([]int64, 0, 4)
	for i, doc := range docs {
		rowid := rowids[i]
		for col, text := range doc {
			for len(perColumn) <= col {
				perColumn = append(perColumn, 0)
			}
			words := tok.words(text)
			perColumn[col] += int64(len(words))
			for off, w := range words {
				if w == "" {
					continue
				}
				docs := byTerm[w]
				if n := len(docs); n > 0 && docs[n-1].rowid == rowid {
					docs[n-1].col = append(docs[n-1].col, col)
					docs[n-1].off = append(docs[n-1].off, off)
					byTerm[w] = docs
					continue
				}
				byTerm[w] = append(docs, fts5OutDoc{
					rowid: rowid,
					col:   []int{col},
					off:   []int{off},
				})
			}
		}
	}
	keys := make([]string, 0, len(byTerm))
	for k := range byTerm {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	terms := make([]fts5OutTerm, 0, len(keys))
	for _, k := range keys {
		terms = append(terms, fts5OutTerm{term: k, marker: '0', docs: byTerm[k]})
	}
	return terms, perColumn
}

// TransferFTS copies a full text table from this database into dst in the C
// layout, so another SQLite build can read it. The table must keep its own
// text: a contentless or external content table is refused, because the copy
// would hold an index without the documents.
//
// dst must be empty of the table and its shadow tables; the caller decides
// whether to create dst with Create.
func (db *DB) TransferFTS(dst *DB, name string) error {
	tab, err := db.tableLookup(name)
	if err != nil {
		return err
	}
	if tab == nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return fmt.Errorf("%w: %s is not a full text table", ErrNoTable, name)
	}
	opts := ftsOptionsFor(tab)
	if opts.contentless() || opts.external() {
		return fmt.Errorf("%w: %s keeps no text of its own", ErrUnsupported, name)
	}
	names, rows, err := db.ftsRelation(tab, nil)
	if err != nil {
		return err
	}
	ncol := len(names)
	colDefs := make([]string, ncol)
	for i := range colDefs {
		colDefs[i] = "c" + strconv.Itoa(i) + " TEXT"
	}
	shadow := []string{
		"CREATE TABLE " + quoteIdent(name+"_data") + "(id INTEGER PRIMARY KEY, block BLOB)",
		"CREATE TABLE " + quoteIdent(name+"_idx") + "(segid, term, pgno, PRIMARY KEY(segid, term)) WITHOUT ROWID",
		"CREATE TABLE " + quoteIdent(name+"_docsize") + "(id INTEGER PRIMARY KEY, sz BLOB)",
		"CREATE TABLE " + quoteIdent(name+"_config") + "(k PRIMARY KEY, v) WITHOUT ROWID",
		"CREATE TABLE " + quoteIdent(name+"_content") + "(id INTEGER PRIMARY KEY, " + strings.Join(colDefs, ", ") + ")",
		"INSERT INTO " + quoteIdent(name+"_config") + " VALUES('version',4)",
		"INSERT INTO " + quoteIdent(name+"_config") + " VALUES('" + ftsOwnerMarker + "',1)",
	}
	tx, err := dst.Begin()
	if err != nil {
		return err
	}
	fail := func(err error) error {
		tx.Rollback()
		return err
	}
	for _, sql := range shadow {
		if _, err := tx.Exec(sql); err != nil {
			return fail(err)
		}
	}
	// The documents, in rowid order, with the declared columns only (a full
	// text relation appends the stored text and the rowid after them).
	tok := ftsTokenizerFor(tab)
	docs := make([][]string, 0, len(rows))
	rowids := make([]int64, 0, len(rows))
	for _, row := range rows {
		if len(row) < ncol {
			return fmt.Errorf("%w: %s row is %d values", ErrCorrupt, name, len(row))
		}
		doc := make([]string, ncol)
		for i := 0; i < ncol; i++ {
			doc[i] = funcBytesText(row[i])
		}
		docs = append(docs, doc)
		rowids = append(rowids, row[len(row)-1].Int)
	}
	_, perColumn := fts5TermsFromRows(docs, rowids, tok)
	// The documents are written in segments of at most fts5SegmentDocs, which
	// is how the C library lays a large index out.
	batch := fts5SegmentDocs
	if batch <= 0 {
		batch = len(docs)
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
		pages, firstTerms, err := fts5PackSegmentInfo(terms, fts5PageSize)
		if err != nil {
			return err
		}
		segments = append(segments, segPages{segid: segid, pages: pages, firstTerms: firstTerms})
		start = end
	}
	insert := func(table string, vals ...any) error {
		marks := make([]string, len(vals))
		for i := range marks {
			marks[i] = "?"
		}
		_, err := tx.ExecArgs("INSERT INTO "+quoteIdent(table)+" VALUES("+strings.Join(marks, ",")+")", vals...)
		return err
	}
	avg := fts5EncodeAverages(int64(len(docs)), perColumn)
	if err := insert(name+"_data", any(Int(1)), any(Blob(avg))); err != nil {
		return err
	}
	encoded := make([]fts5EncodedSegment, 0, len(segments))
	for _, seg := range segments {
		encoded = append(encoded, fts5EncodedSegment{segid: seg.segid, first: 1, last: len(seg.pages)})
	}
	structure := fts5EncodeStructure(1, encoded)
	if err := insert(name+"_data", any(Int(10)), any(Blob(structure))); err != nil {
		return err
	}
	for _, seg := range segments {
		for i, pg := range seg.pages {
			if err := insert(name+"_data", any(Int(fts5SegmentRowid(uint64(seg.segid), i+1))), any(Blob(pg))); err != nil {
				return err
			}
			if seg.firstTerms[i] == "" {
				continue
			}
			// The first page of a segment takes the empty term, as the C writer
			// does; the rest hold the page's first term. The term is a blob
			// because the C seek binds a blob, and a blob sorts after every
			// text value.
			term := seg.firstTerms[i]
			if i == 0 {
				term = ""
			}
			if _, err := tx.ExecArgs("INSERT INTO "+quoteIdent(name+"_idx")+" VALUES(?,?,?)",
				any(Int(seg.segid)), any(Blob([]byte(term))), any(Int(int64(2*(i+1))))); err != nil {
				return err
			}
		}
	}
	for i, doc := range docs {
		counts := make([]int, ncol)
		for c := 0; c < ncol && c < len(doc); c++ {
			counts[c] = len(tok.words(doc[c]))
		}
		if _, err := tx.ExecArgs("INSERT INTO "+quoteIdent(name+"_docsize")+" VALUES(?,?)",
			any(Int(rowids[i])), any(Blob(fts5EncodeDocsize(counts)))); err != nil {
			return err
		}
		vals := make([]any, 0, ncol+1)
		vals = append(vals, any(Int(rowids[i])))
		for c := 0; c < ncol; c++ {
			vals = append(vals, any(Text(doc[c])))
		}
		if err := insert(name+"_content", vals...); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// The virtual table row itself: a parameterised write to sqlite_master is
	// not supported, so the statement is spelled out.
	if _, err := dst.Exec("PRAGMA writable_schema=ON"); err != nil {
		return err
	}
	row := "INSERT INTO sqlite_master(type,name,tbl_name,rootpage,sql) VALUES('table'," +
		quoteValue(Text(name)) + "," + quoteValue(Text(name)) + ",0," + quoteValue(Text(tab.SQL)) + ")"
	if _, err := dst.Exec(row); err != nil {
		return err
	}
	return nil
}

// TransferAllFTS copies every full text table of this database into dst, in the
// C layout. The caller creates dst and decides what to do with it.
func (db *DB) TransferAllFTS(dst *DB) error {
	tables, err := db.Tables()
	if err != nil {
		return err
	}
	for _, tab := range tables {
		if !tab.Virtual || !isBasicFTSModule(tab.Module) {
			continue
		}
		if err := db.TransferFTS(dst, tab.Name); err != nil {
			return err
		}
	}
	return nil
}
