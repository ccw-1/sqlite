package sqlite

import (
	"encoding/binary"
	"math"
	"strings"
)

// rtreeBox bounds a search on a multi dimensional r-tree. An entry plane
// [lo, hi] intersects the box when lo <= hi bound and hi >= lo bound on every
// bounded axis; an unbounded axis prunes nothing.
type rtreeBox struct {
	hasLo []bool
	hasHi []bool
	lo    []float64
	hi    []float64
}

// rtreeQueryBox derives the search box from a WHERE clause. Only comparisons
// that bound an r-tree axis are used; every returned row is filtered again, so
// a looser box is always safe.
func rtreeQueryBox(q *selectQuery, tab *Table) *rtreeBox {
	if q == nil || q.where == nil || tab == nil || len(tab.Columns) < 3 || (len(tab.Columns)-1)%2 != 0 {
		return nil
	}
	ndim := (len(tab.Columns) - 1) / 2
	box := &rtreeBox{hasLo: make([]bool, ndim), hasHi: make([]bool, ndim), lo: make([]float64, ndim), hi: make([]float64, ndim)}
	any := false
	for _, term := range andTerms(q.where) {
		b, ok := term.(*qbin)
		if !ok {
			continue
		}
		var col *qcol
		var num Value
		op := b.op
		if l, ok := b.left.(*qcol); ok {
			if v, ok := constantValue(b.right); ok {
				col, num = l, v
			}
		} else if r, ok := b.right.(*qcol); ok {
			if v, ok := constantValue(b.left); ok {
				col, num, op = r, v, flipComparison(op)
			}
		}
		if col == nil {
			continue
		}
		// The WHERE is not resolved yet when a relation is loaded, so the
		// column is matched by name. A name that could belong to another
		// relation is ignored, which keeps the box a tolerated superset.
		if col.table != "" {
			if !strings.EqualFold(col.table, tab.Name) && (len(q.from) == 0 || !strings.EqualFold(col.table, q.from[0].alias)) {
				continue
			}
		} else if len(q.from) > 1 {
			continue
		}
		ci := columnIndex(tab, col.name)
		if ci < 1 || ci >= len(tab.Columns) {
			continue
		}
		f, err := valueFloat(num)
		if err != nil {
			continue
		}
		// Column 1+2d is the minimum plane of axis d, 2+2d its maximum.
		axis := (ci - 1) / 2
		if axis < 0 || axis >= ndim {
			continue
		}
		switch op {
		case "=":
			box.lo[axis], box.hi[axis] = f, f
			box.hasLo[axis], box.hasHi[axis] = true, true
			any = true
		case "<", "<=":
			// An entry above this plane cannot match.
			if !box.hasHi[axis] || f < box.hi[axis] {
				box.hi[axis], box.hasHi[axis] = f, true
				any = true
			}
		case ">", ">=":
			if !box.hasLo[axis] || f > box.lo[axis] {
				box.lo[axis], box.hasLo[axis] = f, true
				any = true
			}
		}
	}
	if !any {
		return nil
	}
	return box
}

func flipComparison(op string) string {
	switch op {
	case "<":
		return ">"
	case "<=":
		return ">="
	case ">":
		return "<"
	case ">=":
		return "<="
	}
	return op
}

// rtreePruneStats records the node counts of the last pruned walk, which lets a test see that
// pruning happened. It lives on the database, so parallel queries do not share it.
type rtreePruneStats struct {
	visited int
	loaded  int
	pruned  bool
}

// rtreeNodeRelationPruned builds the rows of an r-tree stored in SQLite's node
// format, skipping every subtree whose bounding box cannot intersect the query
// box. It reports how many nodes it visited, which lets a test see the pruning.
func (db *DB) rtreeNodeRelationPruned(tab *Table, box *rtreeBox) ([]string, [][]Value, int, error) {
	node, err := db.tableLookup(rtreeNodeShadowName(tab.Name))
	if err != nil || node == nil {
		return nil, nil, 0, errf("%w: %s", ErrNoTable, rtreeNodeShadowName(tab.Name))
	}
	if len(tab.Columns) < 3 || (len(tab.Columns)-1)%2 != 0 {
		return nil, nil, 0, errf("%w: rtree columns", ErrSyntax)
	}
	ndim := (len(tab.Columns) - 1) / 2
	cellSize := 8 + 8*ndim
	// Nodes are read as the walk reaches them: a pruned search must not read
	// the parts of the tree it skips.
	db.rtreePrune.loaded = 0
	cache := map[int64][]byte{}
	load := func(nodeno int64) ([]byte, error) {
		if b, ok := cache[nodeno]; ok {
			return b, nil
		}
		vals, ok, err := db.getRow(node, nodeno)
		if err != nil {
			return nil, err
		}
		if !ok || len(vals) < 2 || vals[1].Kind != KindBlob {
			return nil, corruptf("rtree node %d is missing", nodeno)
		}
		b := append([]byte(nil), vals[1].Bytes...)
		cache[nodeno] = b
		db.rtreePrune.loaded++
		return b, nil
	}
	root, err := load(1)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(root) < 2 {
		return nil, nil, 0, corruptf("rtree has no root node")
	}
	depth := int64(int16(binary.BigEndian.Uint16(root[0:2])))
	integer := tab.Module == "rtree_i32"
	names := make([]string, len(tab.Columns))
	for i, c := range tab.Columns {
		names[i] = c.Name
	}
	var rows [][]Value
	visited := 0
	coord := func(blob []byte, off int) float64 {
		raw := binary.BigEndian.Uint32(blob[off : off+4])
		if integer {
			return float64(int32(raw))
		}
		return float64(math.Float32frombits(raw))
	}
	// intersects reports whether an entry's box [mins, maxs] meets the query.
	intersects := func(base int, blob []byte) bool {
		for d := 0; d < ndim; d++ {
			// The cell holds the coordinates interleaved: min, max per axis.
			lo := coord(blob, base+8+4*(2*d))
			hi := coord(blob, base+8+4*(2*d+1))
			if box.hasHi[d] && lo > box.hi[d] {
				return false
			}
			if box.hasLo[d] && hi < box.lo[d] {
				return false
			}
		}
		return true
	}
	var walk func(nodeno, level int64) error
	walk = func(nodeno, level int64) error {
		visited++
		blob, err := load(nodeno)
		if err != nil {
			return err
		}
		if len(blob) < 4 {
			return corruptf("rtree node %d is truncated", nodeno)
		}
		n := int(binary.BigEndian.Uint16(blob[2:4]))
		if 4+n*cellSize > len(blob) {
			return corruptf("rtree node %d claims %d entries in %d bytes", nodeno, n, len(blob))
		}
		for i := 0; i < n; i++ {
			base := 4 + i*cellSize
			if !intersects(base, blob) {
				continue
			}
			if level > 0 {
				id := int64(binary.BigEndian.Uint64(blob[base : base+8]))
				if err := walk(id, level-1); err != nil {
					return err
				}
				continue
			}
			row := make([]Value, len(tab.Columns))
			row[0] = Int(int64(binary.BigEndian.Uint64(blob[base : base+8])))
			for d := 0; d < ndim*2; d++ {
				off := base + 8 + 4*d
				if integer {
					row[1+d] = Int(int64(int32(binary.BigEndian.Uint32(blob[off : off+4]))))
				} else {
					row[1+d] = Float(coord(blob, off))
				}
			}
			rows = append(rows, row)
		}
		return nil
	}
	if err := walk(1, depth); err != nil {
		return nil, nil, visited, err
	}
	db.rtreePrune.visited = visited
	db.rtreePrune.pruned = true
	return names, rows, visited, nil
}
