package sqlite

import (
	"bytes"
	"encoding/binary"
	"io"
	"strings"
)

// An index b-tree stores records in key order: a regular index keeps the
// indexed columns followed by the rowid, and a WITHOUT ROWID table keeps the
// whole row with its primary key columns first. The traversal is in-order:
// child[0], key[0], child[1], key[1], ..., child[n].

// indexCursor walks an index b-tree in key order.
type indexCursor struct {
	db     *DB
	root   uint32
	frames []indexFrame
	done   bool
	err    error
	desc   []bool
	coll   []string
	rev    bool
	// valBuf decodes seek keys without allocating on every binary-search probe.
	valBuf []Value
}

type indexFrame struct {
	page []byte
	ph   pageHeader
	// cell is the next cell whose child or key is due.
	cell int
	// key is set on an interior page once the child before cell has been
	// visited, so the cell's own key is emitted next.
	key bool
	// revState steps a reverse walk: 0 descends the right-most child, odd
	// values emit a key, even values descend the child below it, and 2n+1 pops.
	revState int
	// revSet marks a revState chosen by a reverse prefix seek, which the walk
	// must not replace with its default of starting at the frame's last item.
	revSet bool
}

// NewIndexCursor prepares a cursor on an index b-tree (a WITHOUT ROWID table's
// primary key or a secondary index).
func (db *DB) NewIndexCursor(root uint32) (*indexCursor, error) {
	if root == 0 {
		return nil, errf("index has no b-tree root page")
	}
	if int(root) > db.filePages {
		return nil, corruptf("root page %d outside a %d page file", root, db.filePages)
	}
	return &indexCursor{db: db, root: root, frames: make([]indexFrame, 0, 4)}, nil
}

// NewIndexCursorForIndex prepares a cursor with the index's column order and
// collations.
func (db *DB) NewIndexCursorForIndex(idx *Index) (*indexCursor, error) {
	c, err := db.NewIndexCursor(idx.RootPage)
	if err != nil {
		return nil, err
	}
	c.desc = idx.Desc
	c.coll = idx.Collations
	return c, nil
}

// Next returns the next record payload in key order, or io.EOF. A reverse
// cursor walks the tree from its last key.
func (c *indexCursor) Next() ([]byte, error) {
	if c.rev {
		return c.nextReverse()
	}
	if c.err != nil {
		return nil, c.err
	}
	for {
		if c.done {
			return nil, io.EOF
		}
		if len(c.frames) == 0 {
			if err := c.push(c.root); err != nil {
				c.err = err
				return nil, err
			}
		}
		f := &c.frames[len(c.frames)-1]
		switch f.ph.typ {
		case pageLeafIndex:
			if f.cell >= f.ph.nCells {
				c.frames = c.frames[:len(c.frames)-1]
				if len(c.frames) == 0 {
					c.done = true
				}
				continue
			}
			off, err := cellOffset(f.page, f.ph, f.cell)
			if err != nil {
				c.err = err
				return nil, err
			}
			f.cell++
			payload, err := c.db.decodeIndexPayload(f.page, off, pageLeafIndex)
			if err != nil {
				c.err = err
				return nil, err
			}
			return payload, nil
		case pageInteriorIndex:
			if f.key {
				off, err := cellOffset(f.page, f.ph, f.cell)
				if err != nil {
					c.err = err
					return nil, err
				}
				f.key = false
				f.cell++
				payload, err := c.db.decodeIndexPayload(f.page, off, pageInteriorIndex)
				if err != nil {
					c.err = err
					return nil, err
				}
				return payload, nil
			}
			if f.cell > f.ph.nCells {
				// The right-most child has been consumed, so this page is
				// done. Without this the cursor descends into the same child
				// again and repeats its keys forever.
				c.frames = c.frames[:len(c.frames)-1]
				if len(c.frames) == 0 {
					c.done = true
				}
				continue
			}
			var child uint32
			if f.cell < f.ph.nCells {
				off, err := cellOffset(f.page, f.ph, f.cell)
				if err != nil {
					c.err = err
					return nil, err
				}
				if off+4 > len(f.page) {
					c.err = corruptf("interior index cell at %d is truncated", off)
					return nil, c.err
				}
				child = binary.BigEndian.Uint32(f.page[off:])
				f.key = true
			} else {
				// After the last cell comes the right-most child.
				child = f.ph.rightChild
				f.cell++
			}
			if child == 0 {
				c.err = corruptf("interior index page points at page 0")
				return nil, c.err
			}
			if err := c.push(child); err != nil {
				c.err = err
				return nil, err
			}
			continue
		default:
			c.err = errf("%w: index b-tree contains a %s page", ErrCorrupt, f.ph.typ)
			return nil, c.err
		}
	}
}

// nextReverse walks the b-tree from the last key to the first: the right-most
// child, the page key above it, then each child with the key that follows.
func (c *indexCursor) nextReverse() ([]byte, error) {
	if c.err != nil {
		return nil, c.err
	}
	startFrame := func() {
		f := &c.frames[len(c.frames)-1]
		if f.revSet {
			return
		}
		if f.ph.typ == pageInteriorIndex {
			f.revState = 0
		} else {
			f.revState = f.ph.nCells - 1
		}
	}
	for {
		if c.done {
			return nil, io.EOF
		}
		if len(c.frames) == 0 {
			if err := c.push(c.root); err != nil {
				c.err = err
				return nil, err
			}
			startFrame()
		}
		f := &c.frames[len(c.frames)-1]
		switch f.ph.typ {
		case pageLeafIndex:
			if f.revState < 0 {
				c.frames = c.frames[:len(c.frames)-1]
				if len(c.frames) == 0 {
					c.done = true
				}
				continue
			}
			off, err := cellOffset(f.page, f.ph, f.revState)
			if err != nil {
				c.err = err
				return nil, err
			}
			f.revState--
			payload, err := c.db.decodeIndexPayload(f.page, off, pageLeafIndex)
			if err != nil {
				c.err = err
				return nil, err
			}
			return payload, nil
		case pageInteriorIndex:
			n := f.ph.nCells
			s := f.revState
			if s > 2*n {
				c.frames = c.frames[:len(c.frames)-1]
				if len(c.frames) == 0 {
					c.done = true
				}
				continue
			}
			if s%2 == 1 {
				k := (s - 1) / 2
				off, err := cellOffset(f.page, f.ph, n-1-k)
				if err != nil {
					c.err = err
					return nil, err
				}
				f.revState = s + 1
				payload, err := c.db.decodeIndexPayload(f.page, off, pageInteriorIndex)
				if err != nil {
					c.err = err
					return nil, err
				}
				return payload, nil
			}
			var child uint32
			if s == 0 {
				child = f.ph.rightChild
			} else {
				k := (s - 2) / 2
				off, err := cellOffset(f.page, f.ph, n-1-k)
				if err != nil {
					c.err = err
					return nil, err
				}
				if off+4 > len(f.page) {
					c.err = corruptf("interior index cell at %d is truncated", off)
					return nil, c.err
				}
				child = binary.BigEndian.Uint32(f.page[off:])
			}
			f.revState = s + 1
			if child == 0 {
				c.err = corruptf("interior index page points at page 0")
				return nil, c.err
			}
			if err := c.push(child); err != nil {
				c.err = err
				return nil, err
			}
			startFrame()
			continue
		default:
			c.err = errf("%w: index b-tree contains a %s page", ErrCorrupt, f.ph.typ)
			return nil, c.err
		}
	}
}

func (c *indexCursor) push(pgno uint32) error {
	if len(c.frames) >= maxBtreeDepth {
		return corruptf("page %d: b-tree deeper than %d levels", pgno, maxBtreeDepth)
	}
	page, err := c.db.pageView(pgno)
	if err != nil {
		return err
	}
	ph, err := parsePageHeader(page, pgno)
	if err != nil {
		return err
	}
	if ph.typ != pageInteriorIndex && ph.typ != pageLeafIndex {
		return errf("%w: page %d is a %s page, not an index page", ErrCorrupt, pgno, ph.typ)
	}
	c.frames = append(c.frames, indexFrame{page: page, ph: ph})
	return nil
}

// decodeIndexPayload reads an index cell's record. off points at the child
// pointer for an interior page and at the payload length otherwise.
func (db *DB) decodeIndexPayload(page []byte, off int, typ pageType) ([]byte, error) {
	if typ == pageInteriorIndex {
		if off+4 > len(page) {
			return nil, corruptf("interior index cell at %d is truncated", off)
		}
		off += 4
	}
	plen64, n, ok := decodeVarint(page[off:])
	if !ok {
		return nil, corruptf("truncated payload length at offset %d", off)
	}
	plen := int(plen64)
	body := off + n
	if plen < 0 || int64(plen) > db.size || plen > 1<<30-1 {
		return nil, corruptf("payload length %d exceeds the file size %d", plen, db.size)
	}
	local := db.localPayloadSize(plen, false)
	if body+local > len(page) {
		return nil, corruptf("cell at %d: %d local bytes run past the page", off, local)
	}
	if local == plen {
		// The payload lives entirely on an immutable cached page, so the decoder can
		// read it in place. This is the common case for index entries and avoids an
		// allocation on every lookup and seek probe.
		return page[body : body+local], nil
	}
	out := make([]byte, plen)
	copy(out, page[body:body+local])
	if body+local+4 > len(page) {
		return nil, corruptf("cell at %d: overflow pointer runs past the page", off)
	}
	if err := db.readOverflow(page[body+local:], out[local:]); err != nil {
		return nil, err
	}
	return out, nil
}

// SeekPrefix positions the cursor at the first index entry whose leading values
// compare greater than or equal to prefix. Next then walks in index order.
func (c *indexCursor) SeekPrefix(prefix []Value) error {
	c.frames = nil
	c.done = false
	c.err = nil
	return c.seekNode(c.root, prefix, false)
}

// SeekPrefixReverse positions a prefix scan for a reverse walk: it seeks to the
// first key past the prefix and arms the frames so the reverse walk starts at the
// prefix's last key. Without it a reverse walk would start at the prefix's first
// key.
func (c *indexCursor) SeekPrefixReverse(prefix []Value) error {
	c.frames = nil
	c.done = false
	c.err = nil
	c.rev = true
	return c.seekNode(c.root, prefix, true)
}

// compareSeekKey compares a key with the seek prefix: a reverse seek compares the
// prefix columns only, so every key that starts with the prefix counts as equal.
func (c *indexCursor) compareSeekKey(payload []byte, prefix []Value, reverse bool) (int, error) {
	vals, err := DecodeRecordInto(c.valBuf[:0], payload)
	if err != nil {
		return 0, err
	}
	c.valBuf = vals
	n := len(prefix)
	if len(vals) < n {
		n = len(vals)
	}
	for i := 0; i < n; i++ {
		cmp := compareIndexValue(vals[i], prefix[i], collAt(c.coll, i))
		if descAt(c.desc, i) {
			cmp = -cmp
		}
		if cmp != 0 {
			return cmp, nil
		}
	}
	if reverse {
		if len(vals) < len(prefix) {
			return -1, nil
		}
		return 0, nil
	}
	switch {
	case len(vals) < len(prefix):
		return -1, nil
	case len(vals) > len(prefix):
		return 1, nil
	}
	return 0, nil
}

func (c *indexCursor) seekNode(pgno uint32, prefix []Value, reverse bool) error {
	if err := c.push(pgno); err != nil {
		return err
	}
	f := &c.frames[len(c.frames)-1]
	// A forward seek lands on the first key at or after the prefix; a reverse seek
	// lands on the first key past it, so the walk back starts at the prefix's last
	// key. The comparison flips accordingly.
	advance := func(cmp int) bool {
		if reverse {
			return cmp <= 0
		}
		return cmp < 0
	}
	if f.ph.typ == pageInteriorIndex {
		lo, hi := 0, f.ph.nCells
		for lo < hi {
			mid := (lo + hi) / 2
			off, err := cellOffset(f.page, f.ph, mid)
			if err != nil {
				return err
			}
			payload, err := c.db.decodeIndexPayload(f.page, off, pageInteriorIndex)
			if err != nil {
				return err
			}
			cmp, err := c.compareSeekKey(payload, prefix, reverse)
			if err != nil {
				return err
			}
			if advance(cmp) {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < f.ph.nCells {
			off, err := cellOffset(f.page, f.ph, lo)
			if err != nil {
				return err
			}
			if off+4 > len(f.page) {
				return corruptf("interior index cell at %d is truncated", off)
			}
			child := binary.BigEndian.Uint32(f.page[off:])
			f.cell = lo
			f.key = true
			if reverse {
				// Descend the child below this key; the reverse walk resumes with
				// this cell's own key afterwards.
				f.revState = 2 * (f.ph.nCells - lo)
				f.revSet = true
			}
			return c.seekNode(child, prefix, reverse)
		}
		f.cell = f.ph.nCells + 1
		f.key = false
		if reverse {
			f.revState = 0
			f.revSet = true
		}
		return c.seekNode(f.ph.rightChild, prefix, reverse)
	}
	lo, hi := 0, f.ph.nCells
	for lo < hi {
		mid := (lo + hi) / 2
		off, err := cellOffset(f.page, f.ph, mid)
		if err != nil {
			return err
		}
		payload, err := c.db.decodeIndexPayload(f.page, off, pageLeafIndex)
		if err != nil {
			return err
		}
		cmp, err := c.compareSeekKey(payload, prefix, reverse)
		if err != nil {
			return err
		}
		if advance(cmp) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	f.cell = lo
	if reverse {
		f.revState = lo - 1
		f.revSet = true
	}
	return nil
}

func compareIndexPrefix(payload []byte, prefix []Value) (int, error) {
	vals, err := DecodeRecord(payload)
	if err != nil {
		return 0, err
	}
	n := len(prefix)
	if len(vals) < n {
		n = len(vals)
	}
	for i := 0; i < n; i++ {
		if c := compareValues(vals[i], prefix[i]); c != 0 {
			return c, nil
		}
	}
	switch {
	case len(vals) < len(prefix):
		return -1, nil
	case len(vals) > len(prefix):
		return 1, nil
	}
	return 0, nil
}

// compareIndexPrefixOnly compares just the prefix columns, so a key that starts
// with the prefix compares equal however many columns it also carries. A reverse
// prefix seek needs this to find the first key past the prefix.
func compareIndexPrefixOnly(payload []byte, prefix []Value, desc []bool, coll []string) (int, error) {
	vals, err := DecodeRecord(payload)
	if err != nil {
		return 0, err
	}
	n := len(prefix)
	if len(vals) < n {
		n = len(vals)
	}
	for i := 0; i < n; i++ {
		c := compareIndexValue(vals[i], prefix[i], collAt(coll, i))
		if descAt(desc, i) {
			c = -c
		}
		if c != 0 {
			return c, nil
		}
	}
	if len(vals) < len(prefix) {
		return -1, nil
	}
	return 0, nil
}

func compareIndexPrefixOrder(payload []byte, prefix []Value, desc []bool, coll []string) (int, error) {
	vals, err := DecodeRecord(payload)
	if err != nil {
		return 0, err
	}
	n := len(prefix)
	if len(vals) < n {
		n = len(vals)
	}
	for i := 0; i < n; i++ {
		c := compareIndexValue(vals[i], prefix[i], collAt(coll, i))
		if descAt(desc, i) {
			c = -c
		}
		if c != 0 {
			return c, nil
		}
	}
	switch {
	case len(vals) < len(prefix):
		return -1, nil
	case len(vals) > len(prefix):
		return 1, nil
	}
	return 0, nil
}

func descAt(desc []bool, i int) bool {
	return i < len(desc) && desc[i]
}

func collAt(coll []string, i int) string {
	if i < len(coll) {
		return coll[i]
	}
	return ""
}

// compareIndexValue orders two index key parts under a collation. The built-in
// names are tested first, because converting the operands to strings for the user
// collation lookup allocates and this runs for every b-tree key comparison.
func compareIndexValue(a, b Value, coll string) int {
	if a.Kind == KindText && b.Kind == KindText {
		switch coll {
		case "", "BINARY":
			return compareValues(a, b)
		case "NOCASE":
			return compareFoldASCII(a.Bytes, b.Bytes)
		case "RTRIM":
			return bytes.Compare(trimRightSpace(a.Bytes), trimRightSpace(b.Bytes))
		case "DECIMAL":
			return decimalCompareText(string(a.Bytes), string(b.Bytes))
		case "UINT":
			return uintCompare(string(a.Bytes), string(b.Bytes))
		}
		// A name the schema spelled differently, or a user collation.
		up := strings.ToUpper(coll)
		if c, ok := userCollationCompare(up, string(a.Bytes), string(b.Bytes)); ok {
			return c
		}
		switch up {
		case "BINARY":
			return compareValues(a, b)
		case "NOCASE":
			return compareFoldASCII(a.Bytes, b.Bytes)
		case "RTRIM":
			return bytes.Compare(trimRightSpace(a.Bytes), trimRightSpace(b.Bytes))
		case "DECIMAL":
			return decimalCompareText(string(a.Bytes), string(b.Bytes))
		case "UINT":
			return uintCompare(string(a.Bytes), string(b.Bytes))
		}
	}
	return compareValues(a, b)
}

// compareFoldASCII orders two byte strings after folding ASCII letters to
// lower case, which is what the NOCASE collation does. It allocates nothing.
func compareFoldASCII(a, b []byte) int {
	// Folding both operands into stack buffers and comparing them with the block
	// compare was measured on z/OS and is not a win: the copies cost about what the
	// byte loop saves (16 bytes 30 vs 35 ns, 64 bytes 50 vs 50, 256 bytes 90 vs 90),
	// so the loop below stays. BenchmarkCompareFoldASCII keeps the measurement.
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

// trimRightSpace drops trailing spaces from a byte string without copying.
func trimRightSpace(b []byte) []byte {
	for len(b) > 0 && b[len(b)-1] == ' ' {
		b = b[:len(b)-1]
	}
	return b
}

func asciiFold(s string) string {
	b := []byte(s)
	foldASCIIInPlace(b)
	return string(b)
}
