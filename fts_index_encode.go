package sqlite

// Encoding the full text index format that the C library reads.
//
// This is the inverse of the decoders in fts_index_format.go: a leaf page holds
// the terms of a segment in prefix compressed form, each followed by its
// doclist, and an index of term offsets at the end. Writing it lets the C
// library read a full text table this engine wrote.

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// fts5OutDoc is one document of a term with the token positions, as the encoder
// needs them.
type fts5OutDoc struct {
	rowid   int64
	col     []int
	off     []int
	deleted bool
}

// fts5OutTerm is one term to write, with its documents in rowid order.
type fts5OutTerm struct {
	term   string
	marker byte
	docs   []fts5OutDoc
}

// fts5EncodePositions encodes a document's position list. A position is
// column<<32|offset; within a column each value is stored as (value - previous
// + 2), and a new column is written as a 1 followed by the column and
// (offset + 2).
func fts5EncodePositions(dst []byte, doc fts5OutDoc) []byte {
	prev := int64(0)
	for i := range doc.col {
		pos := int64(doc.col[i])<<32 | int64(doc.off[i])
		if int64(doc.col[i]) != prev>>32 {
			dst = appendVarint(dst, 1)
			dst = appendVarint(dst, uint64(doc.col[i]))
			dst = appendVarint(dst, uint64(doc.off[i]+2))
		} else {
			dst = appendVarint(dst, uint64(int64(doc.off[i])-(prev&0x7fffffff)+2))
		}
		prev = pos
	}
	return dst
}

// fts5EncodeDoclist encodes the documents of one term.
func fts5EncodeDoclist(dst []byte, docs []fts5OutDoc) []byte {
	prev := int64(0)
	var positions []byte
	for i, d := range docs {
		if i == 0 {
			dst = appendVarint(dst, uint64(d.rowid))
		} else {
			dst = appendVarint(dst, uint64(d.rowid-prev))
		}
		prev = d.rowid
		if d.deleted {
			dst = appendVarint(dst, 1)
			continue
		}
		positions = fts5EncodePositions(positions[:0], d)
		dst = appendVarint(dst, uint64(len(positions))<<1)
		dst = append(dst, positions...)
	}
	return dst
}

// fts5EncodeLeaf encodes one leaf page holding the given terms.
func fts5EncodeLeaf(terms []fts5OutTerm) ([]byte, error) {
	page := make([]byte, 4)
	var starts []int
	var prev []byte
	for i, t := range terms {
		starts = append(starts, len(page))
		full := append([]byte{t.marker}, t.term...)
		prefix := 0
		if i > 0 {
			for prefix < len(prev) && prefix < len(full) && prev[prefix] == full[prefix] {
				prefix++
			}
			page = appendVarint(page, uint64(prefix))
		}
		page = appendVarint(page, uint64(len(full)-prefix))
		page = append(page, full[prefix:]...)
		prev = full
		page = fts5EncodeDoclist(page, t.docs)
	}
	szLeaf := len(page)
	if szLeaf > 0xffff {
		return nil, fmt.Errorf("full text leaf page is %d bytes, the limit is 65535", szLeaf)
	}
	binary.BigEndian.PutUint16(page[2:4], uint16(szLeaf))
	last := 0
	for _, start := range starts {
		page = appendVarint(page, uint64(start-last))
		last = start
	}
	return page, nil
}

// errFTSPageTooLarge reports that a segment page would need more than the 16-bit
// szLeaf field can describe, which happens when one term has a very long doclist.
// The caller packs fewer terms per segment and retries.
var errFTSPageTooLarge = errors.New("a full text segment page would be larger than 64 KiB")

// fts5PageSize is the block size this encoder writes a segment page in. A test
// may change it to study packing.
var fts5PageSize = 4000

// fts5PackSegment packs the terms of one segment into leaf pages. Terms are
// written in order with prefix compression. A term and its whole doclist stay on
// one page: the page is closed before a term that would not fit, and a doclist
// longer than the target size gets a page of its own. fts5's continuation pages
// (a page whose content starts mid-doclist) are not produced, because the C
// library's reader rejects the way this packer used to lay them out.
func fts5PackSegment(terms []fts5OutTerm, pageSize int) ([][]byte, error) {
	pages, _, err := fts5PackSegmentInfo(terms, pageSize)
	return pages, err
}

// fts5PackSegmentInfo packs a segment and also reports the first term of every
// page ("" for a page that only continues a doclist), which is what the term
// index needs.
func fts5PackSegmentInfo(terms []fts5OutTerm, pageSize int) ([][]byte, []string, error) {
	if pageSize < 64 {
		pageSize = fts5PageSize
	}
	var pages [][]byte
	var firstTerms []string
	curFirst := ""
	var cur []byte
	var idx []int
	var prevPage []byte // previous term written on the current page
	firstRowidOff := 0
	doclistEnd := 4 // where the doclist area ends on this page
	entries := 0    // doclist entries written on the current page

	flush := func() {
		if cur == nil {
			return
		}
		if doclistEnd < 0 {
			doclistEnd = len(cur)
		}
		szLeaf := len(cur)
		binary.BigEndian.PutUint16(cur[2:4], uint16(szLeaf))
		binary.BigEndian.PutUint16(cur[0:2], uint16(firstRowidOff))
		cur = appendVarint(cur, uint64(doclistEnd))
		last := doclistEnd
		for i, s := range idx {
			if i == 0 && s == doclistEnd {
				continue
			}
			cur = appendVarint(cur, uint64(s-last))
			last = s
		}
		pages = append(pages, cur)
		firstTerms = append(firstTerms, curFirst)
		curFirst = ""
		cur, idx, firstRowidOff, entries = nil, nil, 0, 0
		prevPage = nil
		doclistEnd = 4
	}
	open := func() {
		cur = make([]byte, 4)
		idx = nil
		entries = 0
		prevPage = nil
		firstRowidOff = 0
		doclistEnd = 4
	}
	room := func(n int) bool {
		return len(cur)+n+3*(len(idx)+1) <= pageSize
	}
	open()
	entryBytes := func(d fts5OutDoc, absolute bool, prevRowid int64) []byte {
		var b []byte
		if absolute {
			b = appendVarint(b, uint64(d.rowid))
		} else {
			b = appendVarint(b, uint64(d.rowid-prevRowid))
		}
		if d.deleted {
			return append(b, 1)
		}
		pos := fts5EncodePositions(nil, d)
		b = appendVarint(b, uint64(len(pos))<<1)
		return append(b, pos...)
	}

	for ti, t := range terms {
		full := append([]byte{t.marker}, t.term...)
		prefix := 0
		if len(idx) > 0 {
			// The prefix is relative to the previous term on the same page: the
			// first term of a page is stored in full.
			for prefix < len(prevPage) && prefix < len(full) && prevPage[prefix] == full[prefix] {
				prefix++
			}
		}
		headerWith := func(prefixLen int) []byte {
			var h []byte
			if prefixLen > 0 {
				h = appendVarint(h, uint64(prefixLen))
			}
			h = appendVarint(h, uint64(len(full)-prefixLen))
			return append(h, full[prefixLen:]...)
		}
		// Size the whole doclist before starting the term: fts5 splits a doclist
		// across pages with a continuation page, and the C library rejects the
		// way this packer used to write one. A term therefore goes on a single
		// page, which may be larger than the target size when the doclist is
		// longer than a page. C reads a leaf page by its recorded length, so an
		// over-long page is valid.
		var entriesBuf [][]byte
		total := 0
		prevRowid := int64(0)
		for di, d := range t.docs {
			absolute := entries == 0 && di == 0
			b := entryBytes(d, absolute, prevRowid)
			entriesBuf = append(entriesBuf, b)
			total += len(b)
			prevRowid = d.rowid
		}
		header := headerWith(prefix)
		if len(idx) > 0 && !room(len(header)+total) {
			flush()
			open()
			header = headerWith(0)
		}
		prevPage = full
		_ = ti
		if doclistEnd < 0 {
			doclistEnd = len(cur)
		}
		idx = append(idx, len(cur))
		if len(idx) == 1 {
			curFirst = string(full)
		}
		cur = append(cur, header...)
		for _, b := range entriesBuf {
			cur = append(cur, b...)
			entries++
		}
		if len(cur) > 0xffff {
			// szLeaf is a 16-bit field, so a page cannot describe more content.
			// The caller packs fewer terms at a time; see errFTSPageTooLarge.
			return nil, nil, errFTSPageTooLarge
		}
	}
	flush()
	return pages, firstTerms, nil
}
