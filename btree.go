package sqlite

import (
	"encoding/binary"
	"io"
)

type pageType byte

const (
	pageInteriorIndex pageType = 2
	pageInteriorTable pageType = 5
	pageLeafIndex     pageType = 10
	pageLeafTable     pageType = 13
)

func (t pageType) String() string {
	switch t {
	case pageInteriorIndex:
		return "interior index"
	case pageInteriorTable:
		return "interior table"
	case pageLeafIndex:
		return "leaf index"
	case pageLeafTable:
		return "leaf table"
	}
	return "unknown"
}

func (t pageType) isInterior() bool {
	return t == pageInteriorIndex || t == pageInteriorTable
}

// pageHeader is the 8 or 12 byte header at the start of every b-tree page.
// On page 1 the header starts after the 100 byte database header.
type pageHeader struct {
	typ          pageType
	hdrOff       int
	cellsOff     int
	nCells       int
	contentStart int
	rightChild   uint32
}

func parsePageHeader(page []byte, pgno uint32) (pageHeader, error) {
	var ph pageHeader
	ph.hdrOff = 0
	if pgno == 1 {
		ph.hdrOff = headerSize
	}
	if len(page) < ph.hdrOff+8 {
		return ph, corruptf("page %d: %d bytes is too short for a page header", pgno, len(page))
	}
	ph.typ = pageType(page[ph.hdrOff])
	switch ph.typ {
	case pageInteriorIndex, pageInteriorTable, pageLeafIndex, pageLeafTable:
	default:
		return ph, corruptf("page %d: unknown page type %d", pgno, ph.typ)
	}
	ph.nCells = int(binary.BigEndian.Uint16(page[ph.hdrOff+3:]))
	ph.contentStart = int(binary.BigEndian.Uint16(page[ph.hdrOff+5:]))
	if ph.contentStart == 0 && len(page) >= maxPageSize {
		ph.contentStart = maxPageSize
	}
	ph.cellsOff = ph.hdrOff + 8
	if ph.typ.isInterior() {
		ph.rightChild = binary.BigEndian.Uint32(page[ph.hdrOff+8:])
		ph.cellsOff += 4
	}
	if ph.cellsOff+2*ph.nCells > len(page) {
		return ph, corruptf("page %d: %d cells do not fit in %d bytes", pgno, ph.nCells, len(page))
	}
	return ph, nil
}

// cellOffset returns the offset of cell i, whose 2-byte pointer lives in the
// cell pointer array.
func cellOffset(page []byte, ph pageHeader, i int) (int, error) {
	p := ph.cellsOff + 2*i
	if p+2 > len(page) {
		return 0, corruptf("cell pointer %d outside page", i)
	}
	off := int(binary.BigEndian.Uint16(page[p:]))
	if off < ph.cellsOff+2*ph.nCells || off >= len(page) {
		return 0, corruptf("cell %d offset %d outside the cell content area", i, off)
	}
	return off, nil
}

type frame struct {
	page []byte
	ph   pageHeader
	idx  int
	pgno uint32
}

// TableCursor walks a table b-tree in rowid order. Use Next until it returns
// io.EOF. A cursor is not safe for concurrent use, but separate cursors over
// the same DB are.
type TableCursor struct {
	db *DB
	// rc is the read context the cursor walks under, or nil to read the current state.
	rc     *readCtx
	root   uint32
	frames []frame
	done   bool
	err    error
	rev    bool
	// revState steps a reverse walk: 0 descends the right-most child, odd
	// values descend the child of cell n-1-k, and 2n+1 pops.
	revState int
	// lastPgno and lastCellOff locate the cell of the row Next returned most
	// recently, which sqlite_offset uses to find a value's file offset.
	lastPgno    uint32
	lastCellOff int
	// cache holds the pages this cursor has visited, with their parsed headers.
	// A seek descends the same root and interior pages over and over, so the
	// lookups and header parses are worth keeping while a read statement runs.
	cache []cursorPage
}

// cursorPage is one cached page of a cursor's path.
type cursorPage struct {
	pgno uint32
	page []byte
	ph   pageHeader
}

// cursorCacheSize bounds the pages a cursor keeps.
const cursorCacheSize = 8

// NewTableCursor prepares a cursor on the table b-tree rooted at root.
func (db *DB) NewTableCursor(root uint32) (*TableCursor, error) {
	if root == 0 {
		return nil, errf("table has no b-tree root page")
	}
	if int(root) > db.filePages {
		return nil, corruptf("root page %d outside a %d page file", root, db.filePages)
	}
	// Most trees are two or three levels deep, so the frame stack starts with room
	// for four and a point lookup does not allocate while it descends.
	return &TableCursor{db: db, root: root, frames: make([]frame, 0, 4)}, nil
}

// Next returns the next rowid and its record payload in rowid order.
// It returns io.EOF at the end of the b-tree.
func (c *TableCursor) Next() (int64, []byte, error) {
	if c.rev {
		return c.nextReverse()
	}
	if c.err != nil {
		return 0, nil, c.err
	}
	for {
		if c.done {
			return 0, nil, io.EOF
		}
		if len(c.frames) == 0 {
			if err := c.push(c.root); err != nil {
				c.err = err
				return 0, nil, err
			}
		}
		f := &c.frames[len(c.frames)-1]
		if f.ph.typ == pageInteriorTable {
			if f.idx > f.ph.nCells {
				// The right-most child has been consumed.
				c.frames = c.frames[:len(c.frames)-1]
				if len(c.frames) == 0 {
					c.done = true
				}
				continue
			}
			var child uint32
			if f.idx < f.ph.nCells {
				off, err := cellOffset(f.page, f.ph, f.idx)
				if err != nil {
					c.err = err
					return 0, nil, err
				}
				if off+4 > len(f.page) {
					c.err = corruptf("interior cell at %d is truncated", off)
					return 0, nil, c.err
				}
				child = binary.BigEndian.Uint32(f.page[off:])
			} else {
				child = f.ph.rightChild
			}
			f.idx++
			if child == 0 {
				c.err = corruptf("interior table page points at page 0")
				return 0, nil, c.err
			}
			if err := c.push(child); err != nil {
				c.err = err
				return 0, nil, err
			}
			continue
		}
		if f.ph.typ != pageLeafTable {
			c.err = errf("%w: table b-tree contains a %s page", ErrCorrupt, f.ph.typ)
			return 0, nil, c.err
		}
		if f.idx >= f.ph.nCells {
			c.frames = c.frames[:len(c.frames)-1]
			if len(c.frames) == 0 {
				c.done = true
			}
			continue
		}
		off, err := cellOffset(f.page, f.ph, f.idx)
		if err != nil {
			c.err = err
			return 0, nil, err
		}
		f.idx++
		rowid, payload, err := c.decodeLeafCell(f.page, off)
		if err != nil {
			c.err = err
			return 0, nil, err
		}
		c.lastPgno, c.lastCellOff = f.pgno, off
		return rowid, payload, nil
	}
}

// nextReverse walks the table b-tree from the largest rowid to the smallest.
// Interior cells hold no payload, so only the child subtrees matter.
func (c *TableCursor) nextReverse() (int64, []byte, error) {
	if c.err != nil {
		return 0, nil, c.err
	}
	startFrame := func() {
		f := &c.frames[len(c.frames)-1]
		if f.ph.typ == pageInteriorTable {
			f.idx = 0
		} else {
			f.idx = f.ph.nCells - 1
		}
	}
	for {
		if c.done {
			return 0, nil, io.EOF
		}
		if len(c.frames) == 0 {
			if err := c.push(c.root); err != nil {
				c.err = err
				return 0, nil, err
			}
			startFrame()
		}
		f := &c.frames[len(c.frames)-1]
		if f.ph.typ == pageInteriorTable {
			n := f.ph.nCells
			s := f.idx
			if s > n {
				c.frames = c.frames[:len(c.frames)-1]
				if len(c.frames) == 0 {
					c.done = true
				}
				continue
			}
			var child uint32
			if s == 0 {
				child = f.ph.rightChild
			} else {
				off, err := cellOffset(f.page, f.ph, n-s)
				if err != nil {
					c.err = err
					return 0, nil, err
				}
				if off+4 > len(f.page) {
					c.err = corruptf("interior cell at %d is truncated", off)
					return 0, nil, c.err
				}
				child = binary.BigEndian.Uint32(f.page[off:])
			}
			f.idx = s + 1
			if child == 0 {
				c.err = corruptf("interior table page points at page 0")
				return 0, nil, c.err
			}
			if err := c.push(child); err != nil {
				c.err = err
				return 0, nil, err
			}
			startFrame()
			continue
		}
		if f.ph.typ != pageLeafTable {
			c.err = errf("%w: table b-tree contains a %s page", ErrCorrupt, f.ph.typ)
			return 0, nil, c.err
		}
		if f.idx < 0 {
			c.frames = c.frames[:len(c.frames)-1]
			if len(c.frames) == 0 {
				c.done = true
			}
			continue
		}
		off, err := cellOffset(f.page, f.ph, f.idx)
		if err != nil {
			c.err = err
			return 0, nil, err
		}
		f.idx--
		rowid, payload, err := c.decodeLeafCell(f.page, off)
		if err != nil {
			c.err = err
			return 0, nil, err
		}
		c.lastPgno, c.lastCellOff = f.pgno, off
		return rowid, payload, nil
	}
}

// maxBtreeDepth bounds the descent so that a page whose child points back into
// the same branch is reported as corrupt instead of looping. SQLite's own
// limit is far smaller (a file this reader accepts has at most 2^32 pages, and
// a real b-tree stays near 20 levels).
const maxBtreeDepth = 64

func (c *TableCursor) push(pgno uint32) error {
	if len(c.frames) >= maxBtreeDepth {
		return corruptf("page %d: b-tree deeper than %d levels", pgno, maxBtreeDepth)
	}
	// A write transaction mutates pages, so the cache is only used for reads.
	if c.db.tx == nil {
		for i := range c.cache {
			if c.cache[i].pgno == pgno {
				c.frames = append(c.frames, frame{page: c.cache[i].page, ph: c.cache[i].ph, pgno: pgno})
				return nil
			}
		}
	}
	page, err := c.pageView(pgno)
	if err != nil {
		return err
	}
	ph, err := parsePageHeader(page, pgno)
	if err != nil {
		return err
	}
	if ph.typ != pageInteriorTable && ph.typ != pageLeafTable {
		return errf("%w: page %d is a %s page, not a table page", ErrUnsupported, pgno, ph.typ)
	}
	c.frames = append(c.frames, frame{page: page, ph: ph, pgno: pgno})
	if c.db.tx == nil {
		if len(c.cache) >= cursorCacheSize {
			copy(c.cache, c.cache[1:])
			c.cache = c.cache[:len(c.cache)-1]
		}
		c.cache = append(c.cache, cursorPage{pgno: pgno, page: page, ph: ph})
	}
	return nil
}

// decodeLeafCell reads a table leaf cell: payload size varint, rowid varint,
// local payload bytes, and an overflow page pointer when the payload spills.
// The returned payload is a fresh copy.
func (c *TableCursor) decodeLeafCell(page []byte, off int) (int64, []byte, error) {
	plen64, n1, ok := decodeVarint(page[off:])
	if !ok {
		return 0, nil, corruptf("truncated payload length at offset %d", off)
	}
	rid64, n2, ok := decodeVarint(page[off+n1:])
	if !ok {
		return 0, nil, corruptf("truncated rowid at offset %d", off+n1)
	}
	plen := int(plen64)
	body := off + n1 + n2
	// A payload cannot be larger than the file that stores it, and SQLite
	// itself caps a value at 1 GB. Checking before allocating keeps a corrupt
	// length from asking for a huge buffer.
	if plen < 0 || int64(plen) > c.db.size || plen > 1<<30-1 {
		return 0, nil, corruptf("payload length %d exceeds the file size %d", plen, c.db.size)
	}
	local := c.db.localPayloadSize(plen, true)
	if body+local > len(page) {
		return 0, nil, corruptf("cell at %d: %d local bytes run past the page", off, local)
	}
	if local == plen {
		// The whole record lives on an immutable cached page, so the record
		// decoder can read it in place instead of copying it.
		return int64(rid64), page[body : body+local], nil
	}
	out := make([]byte, plen)
	copy(out, page[body:body+local])
	if local < plen {
		if body+local+4 > len(page) {
			return 0, nil, corruptf("cell at %d: overflow pointer runs past the page", off)
		}
		if err := c.db.readOverflow(page[body+local:], out[local:]); err != nil {
			return 0, nil, err
		}
	}
	return int64(rid64), out, nil
}

// readOverflow copies an overflow chain into dst. first points at the 4-byte
// page number stored in the cell.
func (db *DB) readOverflow(first, dst []byte) error {
	if len(first) < 4 {
		return corruptf("overflow pointer is truncated")
	}
	next := binary.BigEndian.Uint32(first)
	have := 0
	for have < len(dst) {
		if next == 0 {
			return corruptf("overflow chain ended after %d of %d bytes", have, len(dst))
		}
		page, err := db.pageView(next)
		if err != nil {
			return err
		}
		n := len(dst) - have
		if max := db.usable - 4; n > max {
			n = max
		}
		copy(dst[have:have+n], page[4:4+n])
		have += n
		next = binary.BigEndian.Uint32(page[0:4])
	}
	return nil
}

// SeekRowid positions the cursor at the first cell with a key at or after
// rowid, so a range scan does not walk the whole table.
func (c *TableCursor) SeekRowid(rowid int64) error {
	// A seek that asks for a rowid at or after the position this cursor already
	// holds usually lands on the same leaf or the one after it, which a join over
	// ascending keys does for every row. Walking forward from the cached position
	// avoids descending the tree again.
	if n := len(c.frames); n > 0 && !c.done && c.err == nil {
		f := &c.frames[n-1]
		if f.ph.typ == pageLeafTable && f.idx >= 0 && f.idx < f.ph.nCells {
			// The forward walk is only valid when the cell at the current
			// position sorts before the requested rowid. After Next the cursor
			// may sit on a later key, and a repeated seek for the previous key
			// must descend the tree again instead of skipping it.
			off, err := cellOffset(f.page, f.ph, f.idx)
			if err != nil {
				c.err = err
				return err
			}
			key, err := leafCellRowid(f.page, off)
			if err != nil {
				c.err = err
				return err
			}
			if key == rowid {
				// The cursor already points at the requested cell. This is the common case for an
				// ascending rowid join, where Next advanced to the next key before the next seek.
				return nil
			}
			if key < rowid {
				if idx, ok, err := leafSeekForward(f.page, f.ph, f.idx, rowid); err != nil {
					c.err = err
					return err
				} else if ok {
					f.idx = idx
					return nil
				}
			}
		}
	}
	c.frames = c.frames[:0]
	c.done = false
	c.err = nil
	if err := c.push(c.root); err != nil {
		c.err = err
		return err
	}
	for {
		f := &c.frames[len(c.frames)-1]
		if f.ph.typ == pageInteriorTable {
			n := f.ph.nCells
			lo, hi := 0, n-1
			pos := n
			for lo <= hi {
				mid := (lo + hi) / 2
				off, err := cellOffset(f.page, f.ph, mid)
				if err != nil {
					return err
				}
				key, err := interiorCellKey(f.page, off)
				if err != nil {
					return err
				}
				if key >= rowid {
					pos = mid
					hi = mid - 1
				} else {
					lo = mid + 1
				}
			}
			var child uint32
			if pos < n {
				off, err := cellOffset(f.page, f.ph, pos)
				if err != nil {
					return err
				}
				if off+4 > len(f.page) {
					return corruptf("interior cell at %d is truncated", off)
				}
				child = binary.BigEndian.Uint32(f.page[off:])
			} else {
				child = f.ph.rightChild
			}
			f.idx = pos + 1
			if child == 0 {
				return corruptf("interior table page points at page 0")
			}
			if err := c.push(child); err != nil {
				return err
			}
			continue
		}
		if f.ph.typ != pageLeafTable {
			return errf("%w: table b-tree contains a %s page", ErrCorrupt, f.ph.typ)
		}
		n := f.ph.nCells
		lo, hi := 0, n-1
		pos := n
		for lo <= hi {
			mid := (lo + hi) / 2
			off, err := cellOffset(f.page, f.ph, mid)
			if err != nil {
				return err
			}
			key, err := leafCellRowid(f.page, off)
			if err != nil {
				return err
			}
			if key >= rowid {
				pos = mid
				hi = mid - 1
			} else {
				lo = mid + 1
			}
		}
		f.idx = pos
		return nil
	}
}

// leafSeekForward looks for the first cell at or after from whose rowid is at
// least rowid. It reports false when the leaf ends before rowid, so the caller
// descends the tree.
func leafSeekForward(page []byte, ph pageHeader, from int, rowid int64) (int, bool, error) {
	if from < 0 || from > ph.nCells {
		return 0, false, nil
	}
	for i := from; i < ph.nCells; i++ {
		off, err := cellOffset(page, ph, i)
		if err != nil {
			return 0, false, err
		}
		key, err := leafCellRowid(page, off)
		if err != nil {
			return 0, false, err
		}
		if key >= rowid {
			return i, true, nil
		}
	}
	return 0, false, nil
}

// interiorCellKey reads the rowid stored in a table interior cell.
func interiorCellKey(page []byte, off int) (int64, error) {
	// An interior table cell is a 4-byte child page number followed by the
	// key, which is the largest rowid in that child.
	if off+4 > len(page) {
		return 0, corruptf("interior cell at %d is truncated", off)
	}
	v, n, ok := decodeVarint(page[off+4:])
	if !ok || off+4+n > len(page) {
		return 0, corruptf("interior cell at %d has no key", off)
	}
	return int64(v), nil
}

// leafCellRowid reads the rowid of a table leaf cell.
func leafCellRowid(page []byte, off int) (int64, error) {
	_, n1, ok := decodeVarint(page[off:])
	if !ok || off+n1 > len(page) {
		return 0, corruptf("leaf cell at %d has no rowid", off)
	}
	v, _, ok := decodeVarint(page[off+n1:])
	if !ok {
		return 0, corruptf("leaf cell at %d has a bad rowid", off)
	}
	return int64(v), nil
}
