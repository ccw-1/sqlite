package sqlite

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync/atomic"
)

type wpIndexPage struct {
	pgno  uint32
	typ   pageType
	cells []wpIndexCell
	right uint32
	// stored marks a page whose buffer already holds the layout of its cells, so
	// a cell appended at the end only needs its own bytes written.
	stored      bool
	storedCells int
	storedUsed  int
}

type wpIndexCell struct {
	raw  []byte
	key  []Value
	left uint32
}

type indexSplit struct {
	promoted    []Value
	promotedRaw []byte // leaf-form cell: payload length, local payload, overflow pointer
	right       uint32
}

func (w *writeTx) allocLeafIndex() uint32 {
	pgno, p := w.alloc()
	p[0] = byte(pageLeafIndex)
	binary.BigEndian.PutUint16(p[5:7], uint16(w.db.usable))
	return pgno
}

func (w *writeTx) loadIndexPage(pgno uint32) (*wpIndexPage, error) {
	if p, ok := w.parsedIndex[pgno]; ok {
		return p, nil
	}
	buf, err := w.page(pgno)
	if err != nil {
		return nil, err
	}
	p := &wpIndexPage{pgno: pgno, typ: pageType(buf[0])}
	if p.typ != pageLeafIndex && p.typ != pageInteriorIndex {
		return nil, fmt.Errorf("%w: page %d is a %s page", ErrUnsupported, pgno, p.typ)
	}
	n := int(binary.BigEndian.Uint16(buf[3:5]))
	cellBase := 8
	if p.typ == pageInteriorIndex {
		p.right = binary.BigEndian.Uint32(buf[8:12])
		cellBase += 4
	}
	if cellBase+2*n > len(buf) {
		return nil, corruptf("index page %d: cell array does not fit", pgno)
	}
	for i := 0; i < n; i++ {
		off := int(binary.BigEndian.Uint16(buf[cellBase+2*i:]))
		if off < cellBase+2*n || off >= len(buf) {
			return nil, corruptf("index page %d: cell %d offset %d", pgno, i, off)
		}
		c, err := w.decodeIndexCell(buf, off, p.typ == pageInteriorIndex)
		if err != nil {
			return nil, err
		}
		p.cells = append(p.cells, c)
	}
	w.parsedIndex[pgno] = p
	return p, nil
}

func (w *writeTx) decodeIndexCell(buf []byte, off int, interior bool) (wpIndexCell, error) {
	c := wpIndexCell{}
	if interior {
		if off+4 > len(buf) {
			return c, corruptf("index cell: truncated child pointer")
		}
		c.left = binary.BigEndian.Uint32(buf[off:])
		off += 4
	}
	plen, n, ok := decodeVarint(buf[off:])
	if !ok {
		return c, corruptf("index cell: bad payload length")
	}
	local := w.db.localPayloadSize(int(plen), false)
	body := off + n
	total := n + local
	if local < int(plen) {
		total += 4
	}
	if interior {
		total += 4
	}
	if body+local > len(buf) {
		return c, corruptf("index cell: local payload runs past page")
	}
	payload := make([]byte, int(plen))
	copy(payload, buf[body:body+local])
	if local < int(plen) {
		p := body + local
		if p+4 > len(buf) {
			return c, corruptf("index cell: truncated overflow pointer")
		}
		if err := w.readTxOverflow(binary.BigEndian.Uint32(buf[p:]), payload[local:]); err != nil {
			return c, err
		}
	}
	c.raw = append([]byte(nil), buf[off-(4):off-(4)+total]...)
	if !interior {
		c.raw = append([]byte(nil), buf[off:off+total]...)
	}
	vals, err := DecodeRecord(payload)
	if err != nil {
		return c, err
	}
	c.key = vals
	return c, nil
}

func (w *writeTx) indexCellPayload(raw []byte) ([]byte, error) {
	plen, n, ok := decodeVarint(raw)
	if !ok {
		return nil, corruptf("index cell: bad payload length")
	}
	local := w.db.localPayloadSize(int(plen), false)
	body := n
	if body+local > len(raw) {
		return nil, corruptf("index cell: local payload runs past cell")
	}
	payload := make([]byte, int(plen))
	copy(payload, raw[body:body+local])
	if local < int(plen) {
		p := body + local
		if p+4 > len(raw) {
			return nil, corruptf("index cell: truncated overflow pointer")
		}
		if err := w.readTxOverflow(binary.BigEndian.Uint32(raw[p:]), payload[local:]); err != nil {
			return nil, err
		}
	}
	return payload, nil
}

func (w *writeTx) storeIndexPage(p *wpIndexPage) error {
	buf, err := w.mutate(p.pgno)
	if err != nil {
		return err
	}
	headerBytes := 8
	if p.typ == pageInteriorIndex {
		headerBytes = 12
	}
	cellBase := headerBytes
	total := 0
	for _, c := range p.cells {
		total += len(c.raw)
	}
	if w.db.usable-total < cellBase+2*len(p.cells) {
		return fmt.Errorf("index page %d: %d cells do not fit", p.pgno, len(p.cells))
	}
	// Only the header and the pointer array are cleared: the cells are written
	// below them and any older bytes there are unreferenced.
	zeroEnd := cellBase + 2*len(p.cells)
	if zeroEnd > len(buf) {
		zeroEnd = len(buf)
	}
	clear(buf[:zeroEnd])
	buf[0] = byte(p.typ)
	binary.BigEndian.PutUint16(buf[3:5], uint16(len(p.cells)))
	binary.BigEndian.PutUint16(buf[5:7], uint16(w.db.usable-total))
	if p.typ == pageInteriorIndex {
		binary.BigEndian.PutUint32(buf[8:12], p.right)
	}
	// Cells are laid out from the end downwards in index order, so appending one
	// puts it below the others and moves nothing.
	off := w.db.usable
	for i := 0; i < len(p.cells); i++ {
		off -= len(p.cells[i].raw)
		binary.BigEndian.PutUint16(buf[cellBase+2*i:], uint16(off))
		copy(buf[off:], p.cells[i].raw)
	}
	p.stored = true
	p.storedCells = len(p.cells)
	p.storedUsed = total
	w.parsedIndex[p.pgno] = p
	return nil
}

// appendIndexPage stores a leaf index page whose only change is one cell
// appended at the end: the other cells already sit where this layout puts them.
func (w *writeTx) appendIndexPage(p *wpIndexPage) error {
	i := len(p.cells) - 1
	c := p.cells[i]
	buf, err := w.mutate(p.pgno)
	if err != nil {
		return err
	}
	cellBase := 8
	if p.typ == pageInteriorIndex {
		cellBase = 12
	}
	off := w.db.usable - p.storedUsed - len(c.raw)
	if off < cellBase+2*len(p.cells) {
		return w.storeIndexPage(p)
	}
	buf[0] = byte(p.typ)
	binary.BigEndian.PutUint16(buf[3:5], uint16(len(p.cells)))
	binary.BigEndian.PutUint16(buf[5:7], uint16(off))
	if p.typ == pageInteriorIndex {
		binary.BigEndian.PutUint32(buf[8:12], p.right)
	}
	binary.BigEndian.PutUint16(buf[cellBase+2*i:], uint16(off))
	copy(buf[off:], c.raw)
	p.stored = true
	p.storedCells = len(p.cells)
	p.storedUsed += len(c.raw)
	w.parsedIndex[p.pgno] = p
	return nil
}

func (p *wpIndexPage) fits(usable int) bool {
	header := 8
	if p.typ == pageInteriorIndex {
		header = 12
	}
	total := header + 2*len(p.cells)
	for _, c := range p.cells {
		total += len(c.raw)
	}
	return total <= usable
}

func (w *writeTx) buildIndexCell(key []Value, payload []byte, left uint32, interior bool) (wpIndexCell, error) {
	local := len(payload)
	maxLocal := ((w.db.usable-12)*64)/255 - 23
	if local > maxLocal {
		local = w.db.localPayloadSize(len(payload), false)
	}
	raw := make([]byte, 0, 4+9+local+4)
	if interior {
		raw = binary.BigEndian.AppendUint32(raw, left)
	}
	raw = appendVarint(raw, uint64(len(payload)))
	raw = append(raw, payload[:local]...)
	if local < len(payload) {
		rest := payload[local:]
		chunk := w.db.usable - 4
		count := (len(rest) + chunk - 1) / chunk
		pages := make([]uint32, count)
		for i := range pages {
			pgno, _ := w.alloc()
			pages[i] = pgno
		}
		for i, pgno := range pages {
			p, _ := w.page(pgno)
			next := uint32(0)
			if i+1 < len(pages) {
				next = pages[i+1]
			}
			binary.BigEndian.PutUint32(p[0:4], next)
			n := len(rest) - i*chunk
			if n > chunk {
				n = chunk
			}
			copy(p[4:4+n], rest[i*chunk:i*chunk+n])
		}
		raw = binary.BigEndian.AppendUint32(raw, pages[0])
	}
	return wpIndexCell{raw: raw, key: w.copyIndexKey(key), left: left}, nil
}

func compareIndexSearchKeys(idx *Index, a, b []Value) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	if idx.keyLen > 0 && n > idx.keyLen {
		n = idx.keyLen
	}
	for i := 0; i < n; i++ {
		c := compareIndexValue(a[i], b[i], collAt(idx.Collations, i))
		if descAt(idx.Desc, i) {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	if idx.keyLen > 0 {
		return 0
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

func compareIndexKeysOrder(a, b []Value, desc []bool, coll []string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		c := compareIndexValue(a[i], b[i], collAt(coll, i))
		if descAt(desc, i) {
			c = -c
		}
		if c != 0 {
			return c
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

func (w *writeTx) indexInsert(idx *Index, tab *Table, rowid int64, vals []Value) error {
	ok, err := idx.matches(tab, rowid, vals)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	key := idx.keyValuesInto(w.keyScratch[:0], tab, rowid, vals)
	w.keyScratch = key
	if idx.Unique && len(idx.cols) > 0 {
		prefix := key[:len(idx.cols)]
		for _, v := range prefix {
			if v.Kind == KindNull {
				goto insertKey
			}
		}
		exists, err := w.indexPrefixExists(idx, idx.RootPage, prefix)
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("%w: UNIQUE constraint failed: %s", ErrConstraint, idx.Name)
		}
	}
insertKey:
	// The key and the payload are copied into the cell, so both come from
	// reusable buffers.
	payload := w.indexPayload(key)
	return w.insertIndex(idx, idx.RootPage, key, payload)
}

func (w *writeTx) indexPrefixExists(idx *Index, root uint32, prefix []Value) (bool, error) {
	// Descend by comparison instead of walking the tree: a unique index over
	// distinct values answers "no" from one path to a leaf, where a walk visited
	// every page and made an insert O(n).
	cmp := func(key []Value) int { return compareIndexPrefixValsOrder(key, prefix, idx.Desc, idx.Collations) }
	pgno := root
	for {
		p, err := w.loadIndexPage(pgno)
		if err != nil {
			return false, err
		}
		i := sort.Search(len(p.cells), func(i int) bool { return cmp(p.cells[i].key) >= 0 })
		if p.typ == pageLeafIndex {
			for j := i; j < len(p.cells) && cmp(p.cells[j].key) == 0; j++ {
				return true, nil
			}
			return false, nil
		}
		if i < len(p.cells) && cmp(p.cells[i].key) == 0 {
			// The interior cell holds a row with this prefix.
			return true, nil
		}
		if i < len(p.cells) {
			pgno = p.cells[i].left
		} else {
			pgno = p.right
		}
	}
}

func compareIndexPrefixValsOrder(key, prefix []Value, desc []bool, coll []string) int {
	n := len(prefix)
	if len(key) < n {
		n = len(key)
	}
	for i := 0; i < n; i++ {
		c := compareIndexValue(key[i], prefix[i], collAt(coll, i))
		if descAt(desc, i) {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	if len(key) < len(prefix) {
		return -1
	}
	return 0
}

func (w *writeTx) insertIndex(idx *Index, root uint32, key []Value, payload []byte) error {
	cell, err := w.buildIndexCell(key, payload, 0, false)
	if err != nil {
		return err
	}
	res, err := w.insertIndexInto(idx, root, key, cell)
	if err != nil {
		return err
	}
	if res == nil {
		return nil
	}
	old, err := w.loadIndexPage(root)
	if err != nil {
		return err
	}
	leftPg, _ := w.alloc()
	left := &wpIndexPage{pgno: leftPg, typ: old.typ, cells: old.cells, right: old.right}
	if err := w.storeIndexPage(left); err != nil {
		return err
	}
	rootCell := indexCellWithLeft(res.promotedRaw, leftPg)
	rootCell.key = res.promoted
	rootPage := &wpIndexPage{pgno: root, typ: pageInteriorIndex, cells: []wpIndexCell{rootCell}, right: res.right}
	return w.storeIndexPage(rootPage)
}

func (w *writeTx) insertIndexInto(idx *Index, pgno uint32, key []Value, cell wpIndexCell) (*indexSplit, error) {
	p, err := w.loadIndexPage(pgno)
	if err != nil {
		return nil, err
	}
	cmp := func(a, b []Value) int { return compareIndexSearchKeys(idx, a, b) }
	i := sort.Search(len(p.cells), func(i int) bool { return cmp(p.cells[i].key, key) >= 0 })
	switch p.typ {
	case pageLeafIndex:
		if i < len(p.cells) && cmp(p.cells[i].key, key) == 0 {
			return nil, fmt.Errorf("%w: duplicate index key", ErrConstraint)
		}
		if i == len(p.cells) && p.stored && p.storedCells == len(p.cells) {
			// Keys that sort after everything on the page, the usual case for
			// an ascending index, only write the new cell.
			p.cells = append(p.cells, cell)
			if p.fits(w.db.usable) {
				return nil, w.appendIndexPage(p)
			}
			return w.splitIndexLeaf(p)
		}
		p.cells = insertIndexCellAt(p.cells, i, cell)
		if p.fits(w.db.usable) {
			return nil, w.storeIndexPage(p)
		}
		return w.splitIndexLeaf(p)
	case pageInteriorIndex:
		child := p.right
		if i < len(p.cells) {
			child = p.cells[i].left
		}
		res, err := w.insertIndexInto(idx, child, key, cell)
		if err != nil || res == nil {
			return nil, err
		}
		if i < len(p.cells) {
			old := p.cells[i]
			p.cells[i] = indexCellWithLeft(res.promotedRaw, old.left)
			p.cells[i].key = res.promoted
			nextCell := indexCellReplaceLeft(old.raw, res.right)
			nextCell.key = old.key
			p.cells = insertIndexCellAt(p.cells, i+1, nextCell)
		} else {
			oldRight := p.right
			p.right = res.right
			newCell := indexCellWithLeft(res.promotedRaw, oldRight)
			newCell.key = res.promoted
			p.cells = append(p.cells, newCell)
		}
		if p.fits(w.db.usable) {
			return nil, w.storeIndexPage(p)
		}
		return w.splitIndexInterior(p)
	}
	return nil, fmt.Errorf("%w: index page type %d", ErrUnsupported, p.typ)
}

func insertIndexCellAt(cells []wpIndexCell, i int, c wpIndexCell) []wpIndexCell {
	cells = append(cells, wpIndexCell{})
	copy(cells[i+1:], cells[i:])
	cells[i] = c
	return cells
}

func (w *writeTx) splitIndexLeaf(p *wpIndexPage) (*indexSplit, error) {
	n := len(p.cells)
	// The split point that balances the two halves is chosen, not the first one
	// that fits: the first fit leaves the left page almost empty, so every later
	// insert lands on the right page and splits again.
	prefix := make([]int, n+1)
	for i, c := range p.cells {
		prefix[i+1] = prefix[i] + len(c.raw)
	}
	total := prefix[n]
	best, bestDiff := -1, math.MaxInt
	for s := 1; s < n; s++ {
		leftBytes := prefix[s]
		rightBytes := total - prefix[s+1]
		if 8+2*s+leftBytes > w.db.usable || 8+2*(n-s-1)+rightBytes > w.db.usable {
			continue
		}
		d := leftBytes - rightBytes
		if d < 0 {
			d = -d
		}
		if d < bestDiff {
			best, bestDiff = s, d
		}
	}
	if best < 0 {
		return nil, fmt.Errorf("index page %d: cannot split a leaf with %d cells", p.pgno, n)
	}
	promoted := p.cells[best]
	leftCells := append([]wpIndexCell(nil), p.cells[:best]...)
	rightCells := append([]wpIndexCell(nil), p.cells[best+1:]...)
	p.cells = leftCells
	if err := w.storeIndexPage(p); err != nil {
		return nil, err
	}
	rp, rbuf := w.alloc()
	rbuf[0] = byte(pageLeafIndex)
	binary.BigEndian.PutUint16(rbuf[5:7], uint16(w.db.usable))
	right := &wpIndexPage{pgno: rp, typ: pageLeafIndex, cells: rightCells}
	if err := w.storeIndexPage(right); err != nil {
		return nil, err
	}
	return &indexSplit{promoted: promoted.key, promotedRaw: append([]byte(nil), promoted.raw...), right: rp}, nil
}

func (w *writeTx) splitIndexInterior(p *wpIndexPage) (*indexSplit, error) {
	n := len(p.cells)
	if n < 3 {
		return nil, fmt.Errorf("index page %d: cannot split an interior page with %d cells", p.pgno, n)
	}
	prefix := make([]int, n+1)
	for i, c := range p.cells {
		prefix[i+1] = prefix[i] + len(c.raw)
	}
	total := prefix[n]
	best, bestDiff := -1, math.MaxInt
	for s := 1; s < n-1; s++ {
		leftBytes := prefix[s]
		rightBytes := total - prefix[s+1]
		if 12+2*s+leftBytes > w.db.usable || 12+2*(n-s-1)+rightBytes > w.db.usable {
			continue
		}
		d := leftBytes - rightBytes
		if d < 0 {
			d = -d
		}
		if d < bestDiff {
			best, bestDiff = s, d
		}
	}
	if best < 0 {
		return nil, fmt.Errorf("index page %d: cannot split an interior page with %d cells", p.pgno, n)
	}
	promoted := p.cells[best]
	leftCells := append([]wpIndexCell(nil), p.cells[:best]...)
	rightCells := append([]wpIndexCell(nil), p.cells[best+1:]...)
	leftRight := p.cells[best].left
	rightRight := p.right
	p.cells = leftCells
	p.right = leftRight
	if err := w.storeIndexPage(p); err != nil {
		return nil, err
	}
	rp, rbuf := w.alloc()
	rbuf[0] = byte(pageInteriorIndex)
	binary.BigEndian.PutUint16(rbuf[5:7], uint16(w.db.usable))
	right := &wpIndexPage{pgno: rp, typ: pageInteriorIndex, cells: rightCells, right: rightRight}
	if err := w.storeIndexPage(right); err != nil {
		return nil, err
	}
	leafRaw := append([]byte(nil), promoted.raw[4:]...)
	return &indexSplit{promoted: promoted.key, promotedRaw: leafRaw, right: rp}, nil
}

// indexCellWithLeft turns a leaf-form index cell into an interior cell by
// prepending the left child. The payload and its overflow chain are reused, so
// a promoted cell does not allocate a second copy of a large key.
func indexCellWithLeft(leafRaw []byte, left uint32) wpIndexCell {
	raw := make([]byte, 4+len(leafRaw))
	binary.BigEndian.PutUint32(raw, left)
	copy(raw[4:], leafRaw)
	return wpIndexCell{raw: raw, left: left}
}

func indexCellReplaceLeft(interiorRaw []byte, left uint32) wpIndexCell {
	raw := append([]byte(nil), interiorRaw...)
	binary.BigEndian.PutUint32(raw, left)
	return wpIndexCell{raw: raw, left: left}
}

// resetIndex empties an index b-tree and frees every page and overflow chain
// it used. The root page itself stays as an empty leaf.
func (w *writeTx) resetIndex(root uint32) error {
	var tree, overflow []uint32
	if err := w.collectIndexPages(root, &tree, &overflow); err != nil {
		return err
	}
	for _, pgno := range overflow {
		if err := w.freePage(pgno); err != nil {
			return err
		}
	}
	for _, pgno := range tree {
		if pgno == root {
			continue
		}
		if err := w.freePage(pgno); err != nil {
			return err
		}
	}
	p := &wpIndexPage{pgno: root, typ: pageLeafIndex}
	return w.storeIndexPage(p)
}

func (w *writeTx) collectIndexPages(pgno uint32, tree, overflow *[]uint32) error {
	*tree = append(*tree, pgno)
	p, err := w.loadIndexPage(pgno)
	if err != nil {
		return err
	}
	if p.typ == pageInteriorIndex {
		for _, c := range p.cells {
			if err := w.collectIndexPages(c.left, tree, overflow); err != nil {
				return err
			}
		}
		if err := w.collectIndexPages(p.right, tree, overflow); err != nil {
			return err
		}
	}
	for _, c := range p.cells {
		first := indexOverflowPointer(c.raw, p.typ == pageInteriorIndex, w.db.usable)
		for first != 0 {
			*overflow = append(*overflow, first)
			page, err := w.page(first)
			if err != nil {
				return err
			}
			first = binary.BigEndian.Uint32(page[0:4])
		}
	}
	return nil
}

func indexOverflowPointer(raw []byte, interior bool, usable int) uint32 {
	off := 0
	if interior {
		off = 4
	}
	plen, n, ok := decodeVarint(raw[off:])
	if !ok {
		return 0
	}
	maxLocal := ((usable-12)*64)/255 - 23
	if int(plen) <= maxLocal {
		return 0
	}
	minLocal := ((usable-12)*32)/255 - 23
	local := minLocal + (int(plen)-minLocal)%(usable-4)
	if local > maxLocal {
		local = minLocal
	}
	need := off + n + local + 4
	if need > len(raw) {
		return 0
	}
	return binary.BigEndian.Uint32(raw[need-4:])
}

func (w *writeTx) rebuildWithoutRowid(tab *Table) error {
	var rows [][]Value
	deleted := w.wrDeleted[tab]
	if err := w.scanWithoutRowidWrite(tab, func(vals []Value) error {
		if deleted != nil {
			key := withoutRowidKey(tab, vals)
			if deleted[string(encodeRecord(key))] {
				return nil
			}
		}
		rows = append(rows, append([]Value(nil), vals...))
		return nil
	}); err != nil {
		return err
	}
	if err := w.resetIndex(tab.RootPage); err != nil {
		return err
	}
	idx := pkIndexForTable(tab)
	for _, vals := range rows {
		key := withoutRowidKey(tab, vals)
		rec := encodeRecord(withoutRowidStorage(tab, vals))
		if err := w.insertIndex(idx, tab.RootPage, key, rec); err != nil {
			return err
		}
	}
	return nil
}

// indexRebuildCount counts index rebuilds, so a test can show that an update of an
// indexed column moves its entry instead of rebuilding the index.
var indexRebuildCount atomic.Int64

func (w *writeTx) rebuildIndex(idx *Index, tab *Table) error {
	indexRebuildCount.Add(1)
	if tab.WithoutRowid {
		if idx.RootPage == tab.RootPage {
			return w.rebuildWithoutRowid(tab)
		}
		if err := w.resetIndex(idx.RootPage); err != nil {
			return err
		}
		return w.scanWithoutRowidWrite(tab, func(vals []Value) error {
			return w.indexInsert(idx, tab, 0, vals)
		})
	}
	if err := w.resetIndex(idx.RootPage); err != nil {
		return err
	}
	return w.scanTable(tab, func(rowid int64, vals []Value) error {
		if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) {
			vals = append([]Value(nil), vals...)
			vals[tab.RowidAlias] = Int(rowid)
		}
		return w.indexInsert(idx, tab, rowid, vals)
	})
}

// indexMoveLimit is the number of entries an index may move in one transaction
// before a single rebuild at commit is cheaper.
const indexMoveLimit = 64

var errIndexKeyInInterior = errors.New("index key is a separator")

// errIndexNeedsRebuild reports that a delete would empty an index leaf. An empty
// leaf inside an index b-tree is corruption for the C library, so the removal is
// left to the rebuild at commit instead of being applied now.
var errIndexNeedsRebuild = errors.New("index tree needs a rebuild")

// indexDelete removes one row's entry from an index leaf. Empty leaves stay in
// the tree so no live separator key is lost; a key that lives in an interior
// page is left for a per-index rebuild at commit.
func (w *writeTx) indexDelete(idx *Index, tab *Table, rowid int64, vals []Value) error {
	ok, err := idx.matches(tab, rowid, vals)
	if err != nil || !ok {
		return err
	}
	key := idx.keyValuesInto(w.keyScratch[:0], tab, rowid, vals)
	w.keyScratch = key
	found, _, err := w.deleteIndexKey(idx, idx.RootPage, key, true)
	if err == nil && !found {
		// The index has no entry for a row that carries one, so it is already out of
		// step. Rebuilding it at commit heals the difference instead of leaving the
		// stale entry behind.
		err = errIndexNeedsRebuild
	}
	if err == errIndexKeyInInterior || err == errIndexNeedsRebuild {
		if w.indexRebuild == nil {
			w.indexRebuild = make(map[*Index]*Table)
		}
		w.indexRebuild[idx] = tab
		return nil
	}
	return err
}

func (w *writeTx) deleteIndexKey(idx *Index, pgno uint32, key []Value, freeOverflow bool) (found, empty bool, err error) {
	p, err := w.loadIndexPage(pgno)
	if err != nil {
		return false, false, err
	}
	cmp := func(a, b []Value) int { return compareIndexSearchKeys(idx, a, b) }
	i := sort.Search(len(p.cells), func(i int) bool { return cmp(p.cells[i].key, key) >= 0 })
	switch p.typ {
	case pageLeafIndex:
		if i >= len(p.cells) || cmp(p.cells[i].key, key) != 0 {
			return false, false, nil
		}
		if len(p.cells) == 1 && pgno != idx.RootPage {
			// Removing the only cell would leave an empty leaf, which the C
			// library treats as corruption. The entry stays and the index is
			// rewritten from its rows at commit.
			return true, false, errIndexNeedsRebuild
		}
		if freeOverflow {
			if err := w.freeIndexOverflow(p.cells[i].raw); err != nil {
				return false, false, err
			}
		}
		p.cells = append(p.cells[:i], p.cells[i+1:]...)
		if err := w.storeIndexPage(p); err != nil {
			return false, false, err
		}
		return true, len(p.cells) == 0, nil
	case pageInteriorIndex:
		if i < len(p.cells) && cmp(p.cells[i].key, key) == 0 {
			left := p.cells[i].left
			// Moving the predecessor up empties the leaf it came from when that
			// leaf holds a single cell, so the removal waits for the rebuild.
			if n, err := w.leftmostIndexLeafCells(idx, left); err != nil {
				return false, false, err
			} else if n <= 1 {
				return false, false, errIndexKeyInInterior
			}
			pred, ok, err := w.maxIndexCell(idx, left)
			if err != nil {
				return false, false, err
			}
			if !ok {
				return false, false, errIndexKeyInInterior
			}
			if _, _, err := w.deleteIndexKey(idx, left, pred.key, false); err != nil {
				return false, false, err
			}
			oldRaw := append([]byte(nil), p.cells[i].raw...)
			if err := w.freeIndexOverflow(oldRaw[4:]); err != nil {
				return false, false, err
			}
			cell := indexCellWithLeft(append([]byte(nil), pred.raw...), left)
			cell.key = pred.key
			p.cells[i] = cell
			if !p.fits(w.db.usable) {
				return false, false, errIndexKeyInInterior
			}
			return true, false, w.storeIndexPage(p)
		}
		child := p.right
		if i < len(p.cells) {
			child = p.cells[i].left
		}
		found, childEmpty, err := w.deleteIndexKey(idx, child, key, freeOverflow)
		if err != nil || !found || !childEmpty {
			return found, false, err
		}
		if w.reclaimEmptyIndexChild(idx, p, i) {
			if len(p.cells) == 0 && p.right == 0 {
				return true, true, nil
			}
			return true, false, w.storeIndexPage(p)
		}
		return true, false, nil
	}
	return false, false, fmt.Errorf("%w: index page type %d", ErrUnsupported, p.typ)
}

// reclaimEmptyIndexChild moves the parent separator into an adjacent leaf and
// drops the empty child. It reports false, leaving the empty leaf reachable,
// when the separator cannot be moved without splitting a page.
func (w *writeTx) reclaimEmptyIndexChild(idx *Index, p *wpIndexPage, i int) bool {
	if len(p.cells) <= 1 {
		return false
	}
	if i < len(p.cells) {
		sibling := p.right
		if i+1 < len(p.cells) {
			sibling = p.cells[i+1].left
		}
		cell := p.cells[i]
		if !w.insertIndexLeafKey(idx, sibling, cell, true) {
			return false
		}
		empty := cell.left
		p.cells = append(p.cells[:i], p.cells[i+1:]...)
		_ = w.freePage(empty)
		return true
	}
	n := len(p.cells)
	sibling := p.cells[n-1].left
	cell := p.cells[n-1]
	if !w.insertIndexLeafKey(idx, sibling, cell, false) {
		return false
	}
	empty := p.right
	p.right = sibling
	p.cells = p.cells[:n-1]
	_ = w.freePage(empty)
	return true
}

func (w *writeTx) insertIndexLeafKey(idx *Index, pgno uint32, sep wpIndexCell, leftmost bool) bool {
	p, err := w.loadIndexPage(pgno)
	if err != nil {
		return false
	}
	if p.typ != pageLeafIndex {
		child := p.right
		if leftmost && len(p.cells) > 0 {
			child = p.cells[0].left
		} else if !leftmost && child == 0 && len(p.cells) > 0 {
			child = p.cells[len(p.cells)-1].left
		}
		return w.insertIndexLeafKey(idx, child, sep, leftmost)
	}
	if len(sep.raw) < 5 {
		return false
	}
	cell := wpIndexCell{key: sep.key, raw: append([]byte(nil), sep.raw[4:]...)}
	cells := append([]wpIndexCell(nil), p.cells...)
	if leftmost {
		cells = insertIndexCellAt(cells, 0, cell)
	} else {
		cells = insertIndexCellAt(cells, len(cells), cell)
	}
	np := &wpIndexPage{pgno: p.pgno, typ: pageLeafIndex, cells: cells}
	if !np.fits(w.db.usable) {
		return false
	}
	return w.storeIndexPage(np) == nil
}

// maxIndexCell returns the largest live entry under pgno. Empty leaves are
// skipped, so a leaf emptied by an earlier delete does not hide an older key in
// a preceding subtree.
func (w *writeTx) maxIndexCell(idx *Index, pgno uint32) (wpIndexCell, bool, error) {
	p, err := w.loadIndexPage(pgno)
	if err != nil {
		return wpIndexCell{}, false, err
	}
	if p.typ == pageLeafIndex {
		if len(p.cells) == 0 {
			return wpIndexCell{}, false, nil
		}
		return p.cells[len(p.cells)-1], true, nil
	}
	if p.right != 0 {
		if c, ok, err := w.maxIndexCell(idx, p.right); err != nil || ok {
			return c, ok, err
		}
	}
	for i := len(p.cells) - 1; i >= 0; i-- {
		if c, ok, err := w.maxIndexCell(idx, p.cells[i].left); err != nil || ok {
			return c, ok, err
		}
	}
	return wpIndexCell{}, false, nil
}

func (w *writeTx) freeIndexOverflow(raw []byte) error {
	next := indexOverflowPointer(raw, false, w.db.usable)
	for next != 0 {
		page, err := w.page(next)
		if err != nil {
			return err
		}
		after := binary.BigEndian.Uint32(page[0:4])
		if err := w.freePage(next); err != nil {
			return err
		}
		next = after
	}
	return nil
}

// scanIndexEntries walks an index b-tree in key order and decodes each cell's
// record. Interior cells are real entries, so they are emitted after their left
// child.
func (w *writeTx) scanIndexEntries(pgno uint32, fn func([]Value) error) error {
	p, err := w.loadIndexPage(pgno)
	if err != nil {
		return err
	}
	if p.typ == pageLeafIndex {
		for _, c := range p.cells {
			payload, err := w.indexCellPayload(c.raw)
			if err != nil {
				return err
			}
			vals, err := DecodeRecord(payload)
			if err != nil {
				return err
			}
			if err := fn(vals); err != nil {
				return err
			}
		}
		return nil
	}
	for _, c := range p.cells {
		if err := w.scanIndexEntries(c.left, fn); err != nil {
			return err
		}
		payload, err := w.indexCellPayload(c.raw[4:])
		if err != nil {
			return err
		}
		vals, err := DecodeRecord(payload)
		if err != nil {
			return err
		}
		if err := fn(vals); err != nil {
			return err
		}
	}
	return w.scanIndexEntries(p.right, fn)
}

func (w *writeTx) indexConflictRowids(idx *Index, key []Value) ([]int64, error) {
	var out []int64
	err := w.scanIndexEntries(idx.RootPage, func(vals []Value) error {
		if len(vals) < len(idx.cols)+1 {
			return nil
		}
		cmp := 0
		for i := 0; i < len(idx.cols); i++ {
			cmp = compareIndexValue(vals[i], key[i], collAt(idx.Collations, i))
			if descAt(idx.Desc, i) {
				cmp = -cmp
			}
			if cmp != 0 {
				break
			}
		}
		if cmp == 0 {
			last := vals[len(vals)-1]
			if last.Kind == KindInt {
				out = append(out, last.Int)
			}
		}
		return nil
	})
	return out, err
}

// leftmostIndexLeafCells returns the number of cells in the left-most leaf of
// the subtree rooted at pgno.
func (w *writeTx) leftmostIndexLeafCells(idx *Index, pgno uint32) (int, error) {
	for depth := 0; depth < maxBtreeDepth; depth++ {
		p, err := w.loadIndexPage(pgno)
		if err != nil {
			return 0, err
		}
		if p.typ == pageLeafIndex {
			return len(p.cells), nil
		}
		if p.typ != pageInteriorIndex {
			return 0, fmt.Errorf("%w: index page type %d", ErrUnsupported, p.typ)
		}
		if len(p.cells) == 0 {
			return 0, nil
		}
		pgno = p.cells[0].left
	}
	return 0, fmt.Errorf("%w: index b-tree deeper than %d levels", ErrUnsupported, maxBtreeDepth)
}

// replaceIndexEntry rewrites the payload of an existing index entry, which is
// how an update of a WITHOUT ROWID row works when the removal of the old entry
// waits for the rebuild at commit.
func (w *writeTx) replaceIndexEntry(idx *Index, pgno uint32, key []Value, payload []byte) error {
	p, err := w.loadIndexPage(pgno)
	if err != nil {
		return err
	}
	cmp := func(a, b []Value) int { return compareIndexSearchKeys(idx, a, b) }
	i := sort.Search(len(p.cells), func(i int) bool { return cmp(p.cells[i].key, key) >= 0 })
	if p.typ == pageInteriorIndex {
		if i < len(p.cells) && cmp(p.cells[i].key, key) == 0 {
			// A WITHOUT ROWID row can live in an interior page; its payload is
			// replaced there, keeping the child pointer.
			old := p.cells[i]
			cell, err := w.buildIndexCell(key, payload, old.left, true)
			if err != nil {
				return err
			}
			p.cells[i] = cell
			if !p.fits(w.db.usable) {
				p.cells[i] = old
				return fmt.Errorf("index entry grew past the page")
			}
			if err := w.storeIndexPage(p); err != nil {
				return err
			}
			return w.freeIndexOverflow(old.raw[4:])
		}
		child := p.right
		if i < len(p.cells) {
			child = p.cells[i].left
		}
		return w.replaceIndexEntry(idx, child, key, payload)
	}
	if p.typ != pageLeafIndex {
		return fmt.Errorf("%w: index page type %d", ErrUnsupported, p.typ)
	}
	if i >= len(p.cells) || cmp(p.cells[i].key, key) != 0 {
		return fmt.Errorf("%w: index entry to replace", ErrNoRow)
	}
	old := p.cells[i]
	cell, err := w.buildIndexCell(key, payload, 0, false)
	if err != nil {
		return err
	}
	p.cells[i] = cell
	if !p.fits(w.db.usable) {
		p.cells[i] = old
		return fmt.Errorf("index entry grew past the page")
	}
	if err := w.storeIndexPage(p); err != nil {
		return err
	}
	return w.freeIndexOverflow(old.raw)
}

// deferredKeyDeleted reports whether this transaction deleted a key from a
// WITHOUT ROWID table's primary index and left its removal to the rebuild.
func (w *writeTx) deferredKeyDeleted(tab *Table, key []Value) bool {
	deleted := w.wrDeleted[tab]
	if deleted == nil {
		return false
	}
	return deleted[string(encodeRecord(key))]
}
