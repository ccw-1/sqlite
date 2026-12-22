package sqlite

// Structural validation for PRAGMA integrity_check. The row scans in
// pragmaIntegrity only prove that the records decode and that each row has its
// index entries; they do not walk the pages. A tree can be malformed in ways
// that only the C library notices (an empty leaf, a separator that does not
// match its child, a page used twice), so the trees are walked here as well.

import (
	"encoding/binary"
	"fmt"
)

// integrityProblems walks every b-tree of the database and returns the problems
// it finds, in the style the C library reports them.
func (db *DB) integrityProblems(tables []*Table, indexes []*Index) []string {
	var problems []string
	indexByRoot := make(map[uint32]*Index, len(indexes))
	for _, idx := range indexes {
		indexByRoot[idx.RootPage] = idx
	}
	// One map for every tree, so a page that two trees share is reported: the C library
	// calls that corruption and a per-tree map cannot see it.
	seen := map[uint32]bool{}
	for _, t := range tables {
		if t.RootPage == 0 || t.Virtual {
			continue
		}
		var err error
		if t.WithoutRowid || indexByRoot[t.RootPage] != nil {
			idx := indexByRoot[t.RootPage]
			if idx == nil {
				idx = pkIndexForTable(t)
			}
			err = db.walkIndexTree(t, idx, t.RootPage, true, seen)
		} else {
			err = db.walkTableTree(t, t.RootPage, true, seen)
		}
		if err != nil {
			problems = append(problems, err.Error())
		}
	}
	for _, idx := range indexes {
		if idx.RootPage == 0 || indexByRoot[idx.RootPage] == nil {
			continue
		}
		// A WITHOUT ROWID primary key index is the table itself and has been
		// walked above; every other index is walked on its own.
		if tab, err := db.tableLookup(idx.Table); err == nil && tab != nil && tab.RootPage == idx.RootPage {
			continue
		}
		if err := db.walkIndexTree(nil, idx, idx.RootPage, true, seen); err != nil {
			problems = append(problems, err.Error())
		}
	}
	return append(problems, db.freelistProblems(seen)...)
}

// freelistProblems validates the freelist against the header and against the pages the
// trees reach: a free page that a tree also holds, a page listed twice, a trunk that points
// outside the file, and a header count that does not match the chain are all corruption the
// C library reports.
func (db *DB) freelistProblems(used map[uint32]bool) []string {
	var problems []string
	pageCount := db.hdr.PageCount
	if pageCount == 0 || int(pageCount) > db.filePages {
		pageCount = uint32(db.filePages)
	}
	free := map[uint32]bool{}
	count := 0
	trunk := db.hdr.FreelistTrunk
	usable := db.usable
	for trunk != 0 {
		if trunk > pageCount {
			problems = append(problems, fmt.Sprintf("freelist trunk %d is outside the file", trunk))
			break
		}
		if free[trunk] {
			problems = append(problems, fmt.Sprintf("freelist page %d appears twice", trunk))
			break
		}
		free[trunk] = true
		count++
		if used[trunk] {
			problems = append(problems, fmt.Sprintf("page %d is both in the freelist and in a tree", trunk))
		}
		page, err := db.pageView(trunk)
		if err != nil {
			problems = append(problems, fmt.Sprintf("freelist trunk %d: %v", trunk, err))
			break
		}
		if len(page) < 8 {
			problems = append(problems, fmt.Sprintf("freelist trunk %d is short", trunk))
			break
		}
		next := binary.BigEndian.Uint32(page[0:4])
		n := int(binary.BigEndian.Uint32(page[4:8]))
		if n < 0 || 8+4*n > usable {
			problems = append(problems, fmt.Sprintf("freelist trunk %d holds %d entries", trunk, n))
			break
		}
		for i := 0; i < n; i++ {
			pg := binary.BigEndian.Uint32(page[8+4*i:])
			if pg == 0 || pg > pageCount {
				problems = append(problems, fmt.Sprintf("freelist trunk %d entry %d is %d", trunk, i, pg))
				continue
			}
			if free[pg] {
				problems = append(problems, fmt.Sprintf("freelist page %d appears twice", pg))
				continue
			}
			free[pg] = true
			count++
			if used[pg] {
				problems = append(problems, fmt.Sprintf("page %d is both in the freelist and in a tree", pg))
			}
		}
		trunk = next
	}
	if got, want := uint32(count), db.hdr.FreelistPages; got != want {
		problems = append(problems, fmt.Sprintf("freelist holds %d pages, the header says %d", got, want))
	}
	return problems
}

// walkTableTree validates a table b-tree: page reachability, cell order, the
// separator of every child, and that no non-root page is empty.
func (db *DB) walkTableTree(t *Table, pgno uint32, root bool, seen map[uint32]bool) error {
	return db.walkTableTreeBounds(t, pgno, root, seen, false, 0, false, 0)
}

// walkTableTreeBounds validates a table page whose keys must lie in
// (lo, hi], where an absent bound is open.
func (db *DB) walkTableTreeBounds(t *Table, pgno uint32, root bool, seen map[uint32]bool, hasLo bool, lo int64, hasHi bool, hi int64) error {
	if seen[pgno] {
		return fmt.Errorf("tree of %s page %d is used more than once", t.Name, pgno)
	}
	seen[pgno] = true
	page, err := db.pageView(pgno)
	if err != nil {
		return fmt.Errorf("tree of %s: %w", t.Name, err)
	}
	ph, err := parsePageHeader(page, pgno)
	if err != nil {
		return fmt.Errorf("tree of %s: %w", t.Name, err)
	}
	if ph.typ != pageLeafTable && ph.typ != pageInteriorTable {
		return fmt.Errorf("tree of %s page %d is a %s page", t.Name, pgno, ph.typ)
	}
	if ph.nCells == 0 {
		// SQLite never leaves an interior page without cells, and the C library reads such
		// a page as corruption. A leaf is only allowed to be empty at the root, where an
		// emptied table lives.
		if !root || ph.typ == pageInteriorTable {
			return fmt.Errorf("tree of %s page %d is an empty %s page", t.Name, pgno, ph.typ)
		}
	}
	var prev int64
	havePrev := false
	for i := 0; i < ph.nCells; i++ {
		off, err := cellOffset(page, ph, i)
		if err != nil {
			return fmt.Errorf("tree of %s: %w", t.Name, err)
		}
		if ph.typ == pageLeafTable {
			key, err := leafCellRowid(page, off)
			if err != nil {
				return fmt.Errorf("tree of %s: %w", t.Name, err)
			}
			if havePrev && key <= prev {
				return fmt.Errorf("tree of %s page %d: rowid %d follows %d", t.Name, pgno, key, prev)
			}
			if hasLo && key <= lo {
				return fmt.Errorf("tree of %s page %d: rowid %d is below its lower bound %d", t.Name, pgno, key, lo)
			}
			if hasHi && key > hi {
				return fmt.Errorf("tree of %s page %d: rowid %d is above its upper bound %d", t.Name, pgno, key, hi)
			}
			prev, havePrev = key, true
			continue
		}
		if off+4 > len(page) {
			return fmt.Errorf("tree of %s page %d: truncated interior cell", t.Name, pgno)
		}
		child := binary.BigEndian.Uint32(page[off:])
		key, err := interiorCellKey(page, off)
		if err != nil {
			return fmt.Errorf("tree of %s: %w", t.Name, err)
		}
		if havePrev && key <= prev {
			return fmt.Errorf("tree of %s page %d: key %d follows %d", t.Name, pgno, key, prev)
		}
		prev, havePrev = key, true
		if err := db.walkTableTreeBounds(t, child, false, seen, hasLo, lo, true, key); err != nil {
			return err
		}
		lo, hasLo = key, true
	}
	if ph.typ == pageInteriorTable {
		if err := db.walkTableTreeBounds(t, ph.rightChild, false, seen, hasLo, lo, hasHi, hi); err != nil {
			return err
		}
	}
	return nil
}

// walkIndexTree validates an index b-tree: reachability, key order under the
// index's comparison rules, separators, and empty pages.
func (db *DB) walkIndexTree(tab *Table, idx *Index, pgno uint32, root bool, seen map[uint32]bool) error {
	return db.walkIndexTreeBounds(tab, idx, pgno, root, seen, nil, nil)
}

// walkIndexTreeBounds validates an index page whose keys must lie in (lo, hi],
// where a nil bound is open.
func (db *DB) walkIndexTreeBounds(tab *Table, idx *Index, pgno uint32, root bool, seen map[uint32]bool, lo, hi []Value) error {
	name := idx.Name
	if name == "" {
		name = "index"
	}
	if seen[pgno] {
		return fmt.Errorf("tree of %s page %d is used more than once", name, pgno)
	}
	seen[pgno] = true
	page, err := db.pageView(pgno)
	if err != nil {
		return fmt.Errorf("tree of %s: %w", name, err)
	}
	ph, err := parsePageHeader(page, pgno)
	if err != nil {
		return fmt.Errorf("tree of %s: %w", name, err)
	}
	if ph.typ != pageLeafIndex && ph.typ != pageInteriorIndex {
		return fmt.Errorf("tree of %s page %d is a %s page", name, pgno, ph.typ)
	}
	if ph.nCells == 0 && (!root || ph.typ == pageInteriorIndex) {
		// An interior page always holds a cell; the C library reads an empty one as
		// corruption. Only a root leaf may be empty, which is an emptied index.
		return fmt.Errorf("tree of %s page %d is an empty %s page", name, pgno, ph.typ)
	}
	cmp := func(a, b []Value) int { return compareIndexSearchKeys(idx, a, b) }
	var prev []Value
	for i := 0; i < ph.nCells; i++ {
		off, err := cellOffset(page, ph, i)
		if err != nil {
			return fmt.Errorf("tree of %s: %w", name, err)
		}
		if ph.typ == pageLeafIndex {
			payload, err := db.decodeIndexPayload(page, off, pageLeafIndex)
			if err != nil {
				return fmt.Errorf("tree of %s: %w", name, err)
			}
			key, err := DecodeRecord(payload)
			if err != nil {
				return fmt.Errorf("tree of %s page %d: %w", name, pgno, err)
			}
			if prev != nil && cmp(prev, key) >= 0 {
				return fmt.Errorf("tree of %s page %d: keys are not in order", name, pgno)
			}
			if lo != nil && cmp(key, lo) <= 0 {
				return fmt.Errorf("tree of %s page %d: a key is below its lower bound", name, pgno)
			}
			if hi != nil && cmp(key, hi) > 0 {
				return fmt.Errorf("tree of %s page %d: a key is above its upper bound", name, pgno)
			}
			prev = key
			continue
		}
		if off+4 > len(page) {
			return fmt.Errorf("tree of %s page %d: truncated interior cell", name, pgno)
		}
		child := binary.BigEndian.Uint32(page[off:])
		payload, err := db.decodeIndexPayload(page, off, pageInteriorIndex)
		if err != nil {
			return fmt.Errorf("tree of %s: %w", name, err)
		}
		key, err := DecodeRecord(payload)
		if err != nil {
			return fmt.Errorf("tree of %s page %d: %w", name, pgno, err)
		}
		if prev != nil && cmp(prev, key) >= 0 {
			return fmt.Errorf("tree of %s page %d: keys are not in order", name, pgno)
		}
		prev = key
		if err := db.walkIndexTreeBounds(tab, idx, child, false, seen, lo, key); err != nil {
			return err
		}
		lo = key
	}
	if ph.typ == pageInteriorIndex {
		if err := db.walkIndexTreeBounds(tab, idx, ph.rightChild, false, seen, lo, hi); err != nil {
			return err
		}
	}
	return nil
}
