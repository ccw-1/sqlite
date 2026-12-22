package sqlite

import (
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
)

// fts5Structure is the decoded structure record of a full text index written
// by another SQLite build (block 10 of %_data).
//
// Layout, from ext/fts5/fts5_index.c: a 4 byte configuration cookie, then the
// V2 magic FF 00 00 01 for a V2 record, then varints for the level count, the
// segment count and the write counter. Each level holds a merge count and a
// page total, then one entry per segment: segment id, first page, last page,
// and for V2 the two origin counters, the tombstone page count, the tombstone
// entry count and the entry count.
type fts5Structure struct {
	cookie     uint32
	v2         bool
	writeCount uint64
	levelMerge []int
	levelPages []int
	levelSegs  [][]fts5Segment
}

type fts5Segment struct {
	id      uint64
	firstPg int
	lastPg  int
	origin1 uint64
	origin2 uint64
	nPgTomb int
	nTomb   int
	nEntry  int
}

const fts5DataStructureID = 10

// fts5SegmentRowid is the %_data rowid of a segment leaf page: segid<<37 |
// pgno, the fts5_dri macro with the doclist-index flag and height zero.
func fts5SegmentRowid(segid uint64, pgno int) int64 {
	return int64(segid)<<37 | int64(pgno)
}

func decodeFTS5Structure(blob []byte) (*fts5Structure, error) {
	// A structure record is a 4-byte cookie followed by the level count, the
	// segment count and the write counter, so an empty index is 7 bytes. The C
	// library writes exactly that for a table with no segments yet, and a check for
	// 8 bytes rejected the index of an external content table before its first
	// rebuild.
	if len(blob) < 7 {
		return nil, fmt.Errorf("%w: full text structure record is %d bytes", ErrCorrupt, len(blob))
	}
	s := &fts5Structure{cookie: binary.BigEndian.Uint32(blob[0:4])}
	i := 4
	if len(blob) >= 8 && blob[4] == 0xff && blob[5] == 0 && blob[6] == 0 && blob[7] == 1 {
		s.v2 = true
		i = 8
	}
	readVarint := func() (uint64, error) {
		if i >= len(blob) {
			return 0, fmt.Errorf("%w: full text structure record is truncated", ErrCorrupt)
		}
		v, n, ok := decodeVarint(blob[i:])
		if !ok {
			return 0, fmt.Errorf("%w: bad varint in the full text structure", ErrCorrupt)
		}
		i += n
		return v, nil
	}
	nLevel, err := readVarint()
	if err != nil {
		return nil, err
	}
	nSegment, err := readVarint()
	if err != nil {
		return nil, err
	}
	if nLevel > 64 || nSegment > 1<<20 {
		return nil, fmt.Errorf("%w: full text structure has %d levels and %d segments", ErrCorrupt, nLevel, nSegment)
	}
	if s.writeCount, err = readVarint(); err != nil {
		return nil, err
	}
	s.levelMerge = make([]int, nLevel)
	s.levelPages = make([]int, nLevel)
	s.levelSegs = make([][]fts5Segment, nLevel)
	remaining := int(nSegment)
	for lvl := 0; lvl < int(nLevel); lvl++ {
		merge, err := readVarint()
		if err != nil {
			return nil, err
		}
		total, err := readVarint()
		if err != nil {
			return nil, err
		}
		if total > uint64(remaining)+uint64(remaining) {
			return nil, fmt.Errorf("%w: level %d claims %d segments", ErrCorrupt, lvl, total)
		}
		s.levelMerge[lvl] = int(merge)
		s.levelPages[lvl] = int(total)
		remaining -= int(total)
		segs := make([]fts5Segment, 0, total)
		for k := uint64(0); k < total; k++ {
			var seg fts5Segment
			if seg.id, err = readVarint(); err != nil {
				return nil, err
			}
			first, err := readVarint()
			if err != nil {
				return nil, err
			}
			last, err := readVarint()
			if err != nil {
				return nil, err
			}
			if last < first || last > 1<<24 {
				return nil, fmt.Errorf("%w: segment %d spans pages %d..%d", ErrCorrupt, seg.id, first, last)
			}
			seg.firstPg, seg.lastPg = int(first), int(last)
			if s.v2 {
				if seg.origin1, err = readVarint(); err != nil {
					return nil, err
				}
				if seg.origin2, err = readVarint(); err != nil {
					return nil, err
				}
				tomb, err := readVarint()
				if err != nil {
					return nil, err
				}
				nt, err := readVarint()
				if err != nil {
					return nil, err
				}
				ne, err := readVarint()
				if err != nil {
					return nil, err
				}
				seg.nPgTomb, seg.nTomb, seg.nEntry = int(tomb), int(nt), int(ne)
			}
			segs = append(segs, seg)
		}
		s.levelSegs[lvl] = segs
	}
	return s, nil
}

// fts5ReadStructure decodes the structure record of an fts table whose index
// was written by another SQLite build.
func (db *DB) fts5ReadStructure(tab *Table) (*fts5Structure, error) {
	data, err := db.tableLookup(tab.Name + "_data")
	if err != nil || data == nil {
		if tab != nil && (tab.Module == "fts3" || tab.Module == "fts4") {
			// An fts3 or fts4 table keeps its index in its own shadow tables, which this
			// engine does not read. Its rows still read, because they come from the
			// content table; only a match needs the index.
			return nil, fmt.Errorf("%w: MATCH on the %s table %s: this engine reads only fts5 inverted indexes, so the rows read but a match does not",
				ErrUnsupported, tab.Module, tab.Name)
		}
		return nil, fmt.Errorf("%w: %s", ErrNoTable, tab.Name+"_data")
	}
	vals, ok, err := db.getRow(data, fts5DataStructureID)
	if err != nil {
		return nil, err
	}
	if !ok || len(vals) < 2 || vals[1].Kind != KindBlob {
		return nil, fmt.Errorf("%w: full text structure record", ErrNoTable)
	}
	return decodeFTS5Structure(vals[1].Bytes)
}

// fts5Term is one term of a leaf page with the rowids of its doclist. The
// marker is the one byte index selector fts5 stores in front of every term
// ('0' for the main index, another digit for a prefix index).
type fts5Term struct {
	marker byte
	term   string
	rowids []int64
	// docs carries the tokens' positions when decodeFTS5LeafPositions was
	// asked for them, one entry per rowid in rowids.
	docs []fts5Doc
	// truncated is set when the doclist continues on the next page. contPartial
	// records that the last document's position list is cut in half; contRowid
	// and contPrev carry the state needed to finish it.
	truncated   bool
	contPartial bool
	contRowid   int64
	contPrev    int64
	contRemain  int
	// positionsSkipped counts entries whose position list was split across
	// pages and could not be recovered. contPos holds the bytes of a split
	// position list until the continuation pages complete it.
	positionsSkipped int
	contPos          []byte
	contDeleted      bool
	// deleted holds the document ids written with the delete flag. A document
	// that any segment marks deleted is gone, whichever segment holds its
	// postings.
	deleted []int64
}

// fts5Doc is one document of a term's doclist with its token positions.
type fts5Doc struct {
	rowid   int64
	col     []int
	off     []int
	deleted bool
}

// decodeFTS5Leaf decodes one leaf page of a segment: its terms and the rowids
// of each term's doclist. The layout, from fts5_index.c: bytes 0..2 hold the
// rowid-list offset, bytes 2..4 the end of the term area (szLeaf); the terms
// start at 4 and are prefix compressed; at szLeaf an index of the term offsets
// follows as varint deltas; each term is followed by its doclist, which holds
// varint rowids (the first absolute, then deltas) each followed by a varint
// (position-list length shifted left one, with the deleted flag in bit 0) and
// the position list bytes.
func decodeFTS5Leaf(blob []byte) ([]fts5Term, error) {
	if len(blob) < 4 {
		return nil, fmt.Errorf("%w: full text leaf is %d bytes", ErrCorrupt, len(blob))
	}
	szLeaf := int(binary.BigEndian.Uint16(blob[2:4]))
	nn := len(blob)
	if szLeaf < 4 || szLeaf > nn {
		return nil, fmt.Errorf("%w: full text leaf has szLeaf %d of %d bytes", ErrCorrupt, szLeaf, nn)
	}
	// Read the page index: the end of the doclist area, then the term offsets
	// as varint deltas accumulated from it (fts5LeafFirstRowidOff and
	// fts5SegiterLoadTerm in fts5_index.c).
	var termOffs []int
	off := szLeaf
	cur := 0
	first := true
	for off < nn {
		v, n, ok := decodeVarint(blob[off:])
		if !ok {
			break
		}
		off += n
		if first {
			// The first value is where the doclist area ends; the first term,
			// when there is one, starts exactly there.
			first = false
			cur = int(v)
			if cur < 4 || cur > szLeaf {
				return nil, fmt.Errorf("%w: doclist area ends at %d", ErrCorrupt, cur)
			}
			if cur < szLeaf {
				termOffs = append(termOffs, cur)
			}
			continue
		}
		cur += int(v)
		if cur < 4 || cur > szLeaf {
			return nil, fmt.Errorf("%w: term offset %d outside the term area", ErrCorrupt, cur)
		}
		termOffs = append(termOffs, cur)
	}
	if len(termOffs) == 0 {
		return nil, nil
	}
	var out []fts5Term
	var prev []byte
	for i, start := range termOffs {
		p := start
		var prefix int
		if i > 0 {
			v, n, ok := decodeVarint(blob[p:])
			if !ok {
				return nil, fmt.Errorf("%w: term %d has no prefix length", ErrCorrupt, i)
			}
			prefix = int(v)
			p += n
		}
		nNew, n, ok := decodeVarint(blob[p:])
		if !ok || p+n+int(nNew) > szLeaf {
			return nil, fmt.Errorf("%w: term %d runs past the term area", ErrCorrupt, i)
		}
		p += n
		if prefix > len(prev) {
			return nil, fmt.Errorf("%w: term %d shares %d bytes of a %d byte term", ErrCorrupt, i, prefix, len(prev))
		}
		term := append(append([]byte(nil), prev[:prefix]...), blob[p:p+int(nNew)]...)
		p += int(nNew)
		prev = term
		// The doclist runs to the start of the next term.
		end := szLeaf
		if i+1 < len(termOffs) {
			end = termOffs[i+1]
		}
		var st fts5DoclistState
		var deleted []int64
		rowids, docs, truncated, err := decodeFTS5Doclist(blob, p, end, szLeaf, true, &st, &deleted)
		if end == szLeaf && len(termOffs) > 0 && i == len(termOffs)-1 {
			// The last doclist on a page stops at szLeaf: it continues only if
			// the next page is marked as a continuation.
			truncated = true
		}
		if err != nil {
			return nil, fmt.Errorf("term %q: %w", term, err)
		}
		// The stored term starts with the index selector byte.
		var marker byte
		text := term
		if len(text) > 0 {
			marker = text[0]
			text = text[1:]
		}
		out = append(out, fts5Term{
			marker: marker, term: string(text), rowids: rowids, docs: docs,
			truncated: truncated, contPartial: st.partial, contRowid: st.rowid,
			contPrev: st.prev, contRemain: st.posRemain, positionsSkipped: st.skipped,
			contPos: append([]byte(nil), st.posBuf...), contDeleted: st.posDeleted,
			deleted: deleted,
		})
	}
	return out, nil
}

// fts5DoclistState is where a doclist stopped when it reached a page boundary.
type fts5DoclistState struct {
	rowid      int64
	prev       int64
	partial    bool
	remain     int
	skipped    int
	posBuf     []byte
	posRemain  int
	posDeleted bool
}

// decodeFTS5Doclist reads the entries of one term's doclist between off and
// end. A doclist that reaches the page boundary (end == szLeaf) stops there and
// reports truncated, keeping the state needed to finish the split entry.
func decodeFTS5Doclist(blob []byte, off, end, szLeaf int, first bool, st *fts5DoclistState, deleted *[]int64) (rowids []int64, docs []fts5Doc, truncated bool, err error) {
	if end > szLeaf {
		end = szLeaf
		truncated = true
	}
	if off >= end {
		return nil, nil, truncated, nil
	}
	rowid := st.rowid
	for off < end {
		v, n, ok := decodeVarint(blob[off:])
		if !ok {
			return nil, nil, truncated, fmt.Errorf("%w: rowid varint", ErrCorrupt)
		}
		off += n
		if first {
			rowid = int64(v)
			first = false
		} else {
			rowid += int64(v)
		}
		nSz, n, ok := decodeVarint(blob[off:])
		if !ok {
			return nil, nil, truncated, fmt.Errorf("%w: position list size", ErrCorrupt)
		}
		off += n
		// Bit 0 of the size word is the delete flag. It marks an entry that a merge
		// should drop, but the entry is still a posting: the C library's query path
		// emits it, and what decides whether a document exists is its size row. The
		// id is recorded in both lists so a caller that has no size rows to consult
		// can drop it.
		isDeleted := nSz&1 != 0
		if isDeleted {
			*deleted = append(*deleted, rowid)
		}
		rowids = append(rowids, rowid)
		posBytes := int(nSz >> 1)
		if off+posBytes > end {
			if end == szLeaf {
				// The page ends inside this entry's position list. Keep the
				// bytes that fit; the continuation page starts with the rest.
				st.rowid, st.prev, st.partial = rowid, 0, true
				st.posBuf = append(st.posBuf[:0], blob[off:end]...)
				st.posRemain = posBytes - len(st.posBuf)
				st.posDeleted = isDeleted
				return rowids, docs, true, nil
			}
			return rowids, docs, truncated, fmt.Errorf("%w: position list runs past the doclist", ErrCorrupt)
		}
		doc := fts5Doc{rowid: rowid, deleted: isDeleted}
		// Each entry's position list starts from zero.
		prev, err := decodeFTS5Positions(blob[off:off+posBytes], &doc, 0)
		if err != nil {
			return nil, nil, truncated, err
		}
		docs = append(docs, doc)
		off += posBytes
		st.rowid, st.prev, st.partial = rowid, prev, false
	}
	return rowids, docs, truncated, nil
}

// decodeFTS5Positions appends the column and offset of every token in a
// position list. A position is a 64-bit value whose high part is the column and
// whose low 31 bits are the offset; each varint stores (value - previous + 2),
// and the value 1 introduces the high part explicitly.
func decodeFTS5Positions(list []byte, doc *fts5Doc, start int64) (int64, error) {
	i := 0
	prev := start
	add := func(pos int64) {
		doc.col = append(doc.col, int(pos>>32))
		doc.off = append(doc.off, int(pos&0x7fffffff))
	}
	for i < len(list) {
		v, n, ok := decodeVarint(list[i:])
		if !ok {
			return prev, fmt.Errorf("%w: position varint", ErrCorrupt)
		}
		i += n
		if v <= 1 {
			if v == 0 {
				// A zero marks the start of the next column's offsets.
				continue
			}
			hi, n, ok := decodeVarint(list[i:])
			if !ok {
				return prev, fmt.Errorf("%w: position high part", ErrCorrupt)
			}
			i += n
			lo, n, ok := decodeVarint(list[i:])
			if !ok {
				return prev, fmt.Errorf("%w: position after high part", ErrCorrupt)
			}
			i += n
			if lo < 2 {
				return prev, fmt.Errorf("%w: position value %d", ErrCorrupt, lo)
			}
			prev = int64(hi)<<32 | int64((lo-2)&0x7fffffff)
			add(prev)
			continue
		}
		prev = prev&(int64(0x7fffffff)<<32) | ((prev + int64(v-2)) & 0x7fffffff)
		add(prev)
	}
	return prev, nil
}

// decodeFTS5Segment decodes every term of a segment, following a doclist that
// continues onto the following pages. pages[i] is page i+1 of the segment.
//
// A continuation page has no terms of its own until after the continuation: it
// starts with the tail of a split position list (from offset 4 to the first
// rowid offset in bytes 0..2) and then the remaining rowid entries, which run
// to the page's first term offset or to its szLeaf.
func decodeFTS5Segment(pages [][]byte) ([]fts5Term, error) {
	var out []fts5Term
	for pi := range pages {
		terms, err := decodeFTS5Leaf(pages[pi])
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", pi+1, err)
		}
		for ti := range terms {
			if !terms[ti].truncated {
				continue
			}
			if err := followFTS5Doclist(pages, pi, &terms[ti]); err != nil {
				return nil, fmt.Errorf("page %d term %q: %w", pi+1, terms[ti].term, err)
			}
		}
		out = append(out, terms...)
	}
	return out, nil
}

// followFTS5Doclist continues a truncated doclist on the pages after pi.
func followFTS5Doclist(pages [][]byte, pi int, term *fts5Term) error {
	pg := pi + 1
	for term.truncated {
		if pg >= len(pages) {
			return nil
		}
		page := pages[pg]
		if len(page) < 4 {
			return corruptf("page %d is truncated", pg+1)
		}
		firstRowid := int(binary.BigEndian.Uint16(page[0:2]))
		if firstRowid > len(page) {
			return corruptf("page %d first rowid offset %d", pg+1, firstRowid)
		}
		szLeaf := int(binary.BigEndian.Uint16(page[2:4]))
		// Finish the position list of the entry the previous page cut in half.
		// The continuation starts at byte 4 and ends where the page's rowid
		// list begins. A position list can span several pages.
		if term.contPartial {
			availEnd := firstRowid
			if availEnd < 4 {
				availEnd = firstTermOffset(page)
				if availEnd == 0 || availEnd > szLeaf {
					availEnd = szLeaf
				}
				if availEnd > len(page) {
					availEnd = len(page)
				}
			}
			avail := availEnd - 4
			if avail < 0 {
				avail = 0
			}
			take := term.contRemain
			if take > avail {
				take = avail
			}
			term.contPos = append(term.contPos, page[4:4+take]...)
			term.contRemain -= take
			if term.contRemain > 0 {
				pg++
				continue
			}
			doc := fts5Doc{rowid: term.contRowid, deleted: term.contDeleted}
			prev, err := decodeFTS5Positions(term.contPos, &doc, 0)
			if err != nil {
				return err
			}
			term.docs = append(term.docs, doc)
			term.contPrev = prev
			term.contPartial = false
			term.contPos = nil
			if firstRowid < 4 {
				// The page held only the tail of the position list. The
				// doclist may continue on the next page.
				pg++
				continue
			}
		}
		if firstRowid < 4 {
			// Not a continuation page: the doclist ended on the previous page.
			term.truncated = false
			return nil
		}
		end := firstTermOffset(page)
		if end == 0 || end > szLeaf {
			end = szLeaf
		}
		if end > len(page) {
			end = len(page)
		}
		// The first rowid written on a page is absolute, not a delta from the
		// previous page.
		st := fts5DoclistState{rowid: term.contRowid, prev: term.contPrev}
		rowids, docs, more, err := decodeFTS5Doclist(page, firstRowid, end, szLeaf, true, &st, &term.deleted)
		if err != nil {
			return err
		}
		term.rowids = append(term.rowids, rowids...)
		term.docs = append(term.docs, docs...)
		term.truncated = more || end == szLeaf
		term.contPartial, term.contRowid, term.contPrev = st.partial, st.rowid, st.prev
		term.contRemain = st.posRemain
		term.contPos = append(term.contPos[:0], st.posBuf...)
		term.contDeleted = st.posDeleted
		term.positionsSkipped += st.skipped
		pg++
	}
	return nil
}

// firstTermOffset reports the offset of the first term of a leaf page, or 0
// when the page holds no terms.
func firstTermOffset(page []byte) int {
	if len(page) < 4 {
		return 0
	}
	szLeaf := int(binary.BigEndian.Uint16(page[2:4]))
	if szLeaf >= len(page) {
		return 0
	}
	v, _, ok := decodeVarint(page[szLeaf:])
	if !ok {
		return 0
	}
	return int(v)
}

// fts5Index is the decoded postings of a full text table's index: every term
// with the rowids of the documents that contain it, merged across segments.
type fts5Index struct {
	terms map[string][]int64
	// pos holds each term's documents with their positions, which the
	// vocabulary of a table reports (fts5vocab).
	pos map[string][]fts5Doc
	// docs counts the decoded documents, which is what the vocabulary of a
	// plain index reports.
	docs int
}

// fts5ReadIndex decodes the whole postings list of a full text table whose
// index was written by another SQLite build. Segments hold disjoint document
// sets, so merging a term's doclists means concatenating them in rowid order.
func (db *DB) fts5ReadIndex(tab *Table) (*fts5Index, error) {
	s, err := db.fts5ReadStructure(tab)
	if err != nil {
		return nil, err
	}
	data, err := db.tableLookup(tab.Name + "_data")
	if err != nil || data == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoTable, tab.Name+"_data")
	}
	idx := &fts5Index{terms: map[string][]int64{}, pos: map[string][]fts5Doc{}}
	seen := map[int64]bool{}
	// A document id can appear in several segments: a delete marks it deleted in a
	// new segment while the segment that held it may still list it, and a later
	// insert can reuse the id in a segment of its own. The C library treats the
	// newest occurrence as the truth, so the segments are walked in structure order
	// (oldest first) and the last entry for an id wins. Treating any delete marker
	// as final dropped a document that was deleted and then re-inserted with the
	// same rowid.
	live := map[int64]bool{}
	for _, segs := range s.levelSegs {
		for _, sg := range segs {
			var pages [][]byte
			for pg := sg.firstPg; pg <= sg.lastPg; pg++ {
				vals, ok, err := db.getRow(data, fts5SegmentRowid(sg.id, pg))
				if err != nil {
					return nil, err
				}
				if !ok || len(vals) < 2 || vals[1].Kind != KindBlob {
					return nil, corruptf("segment %d page %d has no block", sg.id, pg)
				}
				pages = append(pages, vals[1].Bytes)
			}
			terms, err := decodeFTS5Segment(pages)
			if err != nil {
				return nil, fmt.Errorf("segment %d: %w", sg.id, err)
			}
			for _, term := range terms {
				if term.marker != '0' {
					// A prefix index entry, not part of the main vocabulary.
					continue
				}
				if len(term.docs) == len(term.rowids) {
					for _, d := range term.docs {
						live[d.rowid] = !d.deleted
					}
				} else {
					for _, gid := range term.deleted {
						live[gid] = false
					}
					for _, rid := range term.rowids {
						live[rid] = true
					}
				}
				idx.terms[term.term] = append(idx.terms[term.term], term.rowids...)
				idx.pos[term.term] = append(idx.pos[term.term], term.docs...)
				for _, rid := range term.rowids {
					seen[rid] = true
				}
			}
		}
	}
	// A document exists exactly when it has a size row: the delete path removes that
	// row, and a segment can still carry postings for an id it no longer covers (a
	// delete marks the id in a new segment while the old segment keeps its copy). The
	// C library answers from the size rows the same way, so a marker in a later
	// segment does not remove a document that still has a size row, and a live copy in
	// an older segment does not resurrect one that has lost it. When the table keeps
	// no sizes (columnsize=0), the segments decide and the last occurrence wins.
	keep, err := db.fts5DocumentIDs(tab)
	if err != nil {
		return nil, err
	}
	for term, rows := range idx.terms {
		if keep != nil {
			filtered := rows[:0]
			for _, rid := range rows {
				if keep[rid] {
					filtered = append(filtered, rid)
				}
			}
			rows = filtered
			if docs := idx.pos[term]; len(docs) > 0 {
				kept := docs[:0]
				for _, d := range docs {
					if keep[d.rowid] {
						kept = append(kept, d)
					}
				}
				idx.pos[term] = kept
			}
		} else if len(live) > 0 {
			kept := rows[:0]
			for _, rid := range rows {
				if live[rid] {
					kept = append(kept, rid)
				}
			}
			rows = kept
			if docs := idx.pos[term]; docs != nil {
				keptDocs := docs[:0]
				for _, d := range docs {
					if live[d.rowid] {
						keptDocs = append(keptDocs, d)
					}
				}
				idx.pos[term] = keptDocs
			}
		}
		rows = dedupeFTS5Rowids(rows)
		sort.Slice(rows, func(i, j int) bool { return rows[i] < rows[j] })
		if docs := idx.pos[term]; len(docs) > 1 {
			byRow := make(map[int64]fts5Doc, len(docs))
			order := make([]int64, 0, len(docs))
			for _, d := range docs {
				if _, ok := byRow[d.rowid]; !ok {
					order = append(order, d.rowid)
				}
				byRow[d.rowid] = d
			}
			docs = docs[:0]
			for _, rid := range order {
				docs = append(docs, byRow[rid])
			}
			sort.Slice(docs, func(i, j int) bool { return docs[i].rowid < docs[j].rowid })
			idx.pos[term] = docs
		}
		if len(rows) == 0 {
			delete(idx.terms, term)
			continue
		}
		idx.terms[term] = rows
	}
	if len(live) > 0 {
		for rid := range seen {
			if !live[rid] {
				delete(seen, rid)
			}
		}
	}
	if keep != nil {
		for rid := range seen {
			if !keep[rid] {
				delete(seen, rid)
			}
		}
	}
	idx.docs = len(seen)
	return idx, nil
}

func dedupeFTS5Rowids(rows []int64) []int64 {
	if len(rows) < 2 {
		return rows
	}
	out := rows[:1]
	for _, rid := range rows[1:] {
		dup := false
		for _, prev := range out {
			if prev == rid {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, rid)
		}
	}
	return out
}

// fts5DocumentIDs returns the document ids that have a size row, or nil when the
// table keeps none (a columnsize=0 table), in which case the caller must fall back
// to what the segments say.
func (db *DB) fts5DocumentIDs(tab *Table) (map[int64]bool, error) {
	docsize, err := db.tableLookup(ftsDocsizeName(tab.Name))
	if err != nil || docsize == nil {
		return nil, nil
	}
	// A columnsize=0 table keeps only the id column, so it has no document sizes to
	// answer from and the segments decide.
	hasSize := false
	for _, c := range docsize.Columns {
		if strings.EqualFold(c.Name, "sz") {
			hasSize = true
		}
	}
	if !hasSize {
		return nil, nil
	}
	ids := map[int64]bool{}
	rows, err := db.Query("SELECT rowid FROM " + quoteIdent(ftsDocsizeName(tab.Name)))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		v := rows.Values()
		if len(v) > 0 && v[0].Kind == KindInt {
			ids[v[0].Int] = true
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// ftsMatchPatternForQuery finds the pattern of a MATCH on the given full text
// table in a query's WHERE clause. It runs before the WHERE is resolved, so the
// operand is matched by name: the table name, its alias, or (for a one column
// table) the column name.
func ftsMatchPatternForQuery(q *selectQuery, tab *Table) (string, bool) {
	if q == nil || q.where == nil || tab == nil {
		return "", false
	}
	var alias string
	for _, f := range q.from {
		if strings.EqualFold(f.table, tab.Name) {
			alias = f.alias
		}
	}
	var found string
	ok := false
	walkFTSMatches(q.where, func(m *qmatches) {
		if ok {
			return
		}
		c, isCol := m.left.(*qcol)
		if !isCol {
			return
		}
		name := c.table
		if name == "" {
			name = c.name
		}
		if !strings.EqualFold(name, tab.Name) && (alias == "" || !strings.EqualFold(name, alias)) && len(tab.Columns) != 1 {
			return
		}
		lit, isLit := m.pattern.(*qlit)
		if !isLit || lit.v.Kind == KindNull {
			return
		}
		found, ok = lit.v.Text(EncUTF8), true
	})
	return found, ok
}

// walkFTSMatches visits every MATCH node of an expression.
func walkFTSMatches(e qexpr, fn func(*qmatches)) {
	switch x := e.(type) {
	case *qmatches:
		fn(x)
		walkFTSMatches(x.left, fn)
		walkFTSMatches(x.pattern, fn)
	case *qbin:
		walkFTSMatches(x.left, fn)
		walkFTSMatches(x.right, fn)
	case *qnot:
		walkFTSMatches(x.e, fn)
	case *qbetween:
		walkFTSMatches(x.left, fn)
		walkFTSMatches(x.lo, fn)
		walkFTSMatches(x.hi, fn)
	case *inExpr:
		walkFTSMatches(x.left, fn)
		for _, it := range x.list {
			walkFTSMatches(it, fn)
		}
	case *funcExpr:
		for _, a := range x.args {
			walkFTSMatches(a, fn)
		}
	case *qcase:
		walkFTSMatches(x.base, fn)
		walkFTSMatches(x.els, fn)
		for _, w := range x.whens {
			walkFTSMatches(w.when, fn)
			walkFTSMatches(w.then, fn)
		}
	}
}

// ftsIndexDocids evaluates a simple MATCH pattern (one word, optionally a
// prefix) against a full text index written by another SQLite build. It reports
// false for anything more complex, which keeps the content scan.
func (db *DB) ftsIndexDocids(tab *Table, pattern string) (map[int64]bool, bool, error) {
	tk := ftsTokenizerFor(tab)
	q, err := parseFTSQueryTok(pattern, tk)
	if err != nil {
		return nil, false, nil
	}
	if q == nil || q.op != 0 || q.term == nil || len(q.term.words) != 1 {
		return nil, false, nil
	}
	idx, err := db.fts5ReadIndex(tab)
	if err != nil {
		return nil, false, err
	}
	word := q.term.words[0]
	out := map[int64]bool{}
	if q.term.prefix {
		for term, rows := range idx.terms {
			if strings.HasPrefix(term, word) {
				for _, r := range rows {
					out[r] = true
				}
			}
		}
	} else {
		for _, r := range idx.terms[word] {
			out[r] = true
		}
	}
	return out, true, nil
}
