package sqlite

// rtreecheck() and the structure it validates.
//
// The C library's rtreecheck function walks the node b-tree of an r-tree table
// and reports every problem it finds, one line per problem, or "ok". This engine
// writes the same node format, so the check below does the same three things the C
// one does: it requires the root node, it walks every child node listed by its
// parent, and it compares each entry's coordinates with the schema (a minimum no
// greater than its maximum, one pair per dimension) and each node's bounding box
// with its parent's. A table this engine created with the older flat shadow table
// is checked row by row instead.

import (
	"encoding/binary"
	"fmt"
	"math"
	"strings"
)

// rtreeDiagnostics collects the problems a check found.
type rtreeDiagnostics struct {
	lines []string
}

func (d *rtreeDiagnostics) addf(format string, args ...any) {
	d.lines = append(d.lines, fmt.Sprintf(format, args...))
}

func (d *rtreeDiagnostics) result() string {
	if len(d.lines) == 0 {
		return "ok"
	}
	return strings.Join(d.lines, "\n")
}

// rtreeCheck validates an r-tree table and answers what PRAGMA integrity_check
// would say about it: "ok" or one line per problem.
func (db *DB) rtreeCheck(name string) (Value, error) {
	tab, err := db.tableLookup(name)
	if err != nil {
		return Value{}, err
	}
	if tab == nil {
		return Value{}, fmt.Errorf("%w: %s", ErrNoTable, name)
	}
	if tab.Module != "rtree" && tab.Module != "rtree_i32" {
		return Value{}, fmt.Errorf("%s is not an rtree table", name)
	}
	if len(tab.Columns) < 3 || (len(tab.Columns)-1)%2 != 0 {
		return Text("rtreecheck: the schema does not have an id and coordinate pairs"), nil
	}
	ndim := (len(tab.Columns) - 1) / 2
	var d rtreeDiagnostics
	node, nerr := db.tableLookup(rtreeNodeShadowName(tab.Name))
	flat, ferr := db.tableLookup(rtreeShadowName(tab.Name))
	switch {
	case nerr == nil && node != nil:
		db.rtreeCheckNodes(tab, ndim, &d)
	case ferr == nil && flat != nil:
		db.rtreeCheckFlat(tab, ndim, &d)
	default:
		d.addf("rtreecheck: no storage for %s", tab.Name)
	}
	return Text(d.result()), nil
}

// rtreeCheckFlat validates a table this engine stored as one shadow row per entry.
func (db *DB) rtreeCheckFlat(tab *Table, ndim int, d *rtreeDiagnostics) {
	shadow, err := db.tableLookup(rtreeShadowName(tab.Name))
	if err != nil || shadow == nil {
		d.addf("rtreecheck: no %s table", rtreeShadowName(tab.Name))
		return
	}
	seen := make(map[int64]bool)
	err = db.scanTable(shadow, func(rowid int64, vals []Value) error {
		if shadow.RowidAlias >= 0 && shadow.RowidAlias < len(vals) {
			vals[shadow.RowidAlias] = Int(rowid)
		}
		if seen[rowid] {
			d.addf("rtreecheck: rowid %d appears twice", rowid)
		}
		seen[rowid] = true
		if len(vals) < 1+2*ndim {
			d.addf("rtreecheck: entry %d has %d values, want %d", rowid, len(vals), 1+2*ndim)
			return nil
		}
		if vals[0].Kind != KindNull && vals[0].Kind != KindInt {
			d.addf("rtreecheck: entry %d has a non-integer id", rowid)
		}
		for dim := 0; dim < ndim; dim++ {
			lo, loErr := valueFloat(vals[1+2*dim])
			hi, hiErr := valueFloat(vals[2+2*dim])
			if loErr != nil || hiErr != nil {
				d.addf("rtreecheck: entry %d dimension %d is not a number", rowid, dim)
				continue
			}
			if lo > hi {
				d.addf("rtreecheck: entry %d dimension %d has a minimum greater than its maximum (%g > %g)", rowid, dim, lo, hi)
			}
		}
		return nil
	})
	if err != nil {
		d.addf("rtreecheck: %v", err)
	}
}

// rtreeCheckNodes validates a table stored in the C library's node format.
func (db *DB) rtreeCheckNodes(tab *Table, ndim int, d *rtreeDiagnostics) {
	node, err := db.tableLookup(rtreeNodeShadowName(tab.Name))
	if err != nil || node == nil {
		d.addf("rtreecheck: no %s table", rtreeNodeShadowName(tab.Name))
		return
	}
	nodes := map[int64][]byte{}
	if err := db.scanTable(node, func(rowid int64, vals []Value) error {
		if len(vals) < 2 || vals[1].Kind != KindBlob {
			d.addf("rtreecheck: node %d has no blob", rowid)
			return nil
		}
		nodes[rowid] = append([]byte(nil), vals[1].Bytes...)
		return nil
	}); err != nil {
		d.addf("rtreecheck: %v", err)
		return
	}
	root, ok := nodes[1]
	if !ok {
		d.addf("rtreecheck: the root node is missing")
		return
	}
	if len(root) < 4 {
		d.addf("rtreecheck: the root node is truncated")
		return
	}
	depth := int(int16(binary.BigEndian.Uint16(root[0:2])))
	if depth < 0 || depth > 40 {
		d.addf("rtreecheck: the root node claims depth %d", depth)
		return
	}
	// A node is a 4-byte header (depth and cell count) followed by cells of an
	// 8-byte rowid and two big-endian 32-bit coordinates per dimension.
	cellSize := 8 + 8*ndim
	visited := make(map[int64]bool)
	leaves := make(map[int64]bool)
	var walk func(nodeno int64, level int, parent *[][2]float64) int
	walk = func(nodeno int64, level int, parent *[][2]float64) int {
		if visited[nodeno] {
			d.addf("rtreecheck: node %d is reachable twice", nodeno)
			return 0
		}
		visited[nodeno] = true
		blob, ok := nodes[nodeno]
		if !ok {
			d.addf("rtreecheck: node %d is listed but missing", nodeno)
			return 0
		}
		if len(blob) < 4 {
			d.addf("rtreecheck: node %d is truncated", nodeno)
			return 0
		}
		n := int(binary.BigEndian.Uint16(blob[2:4]))
		if 4+n*cellSize > len(blob) {
			d.addf("rtreecheck: node %d claims %d cells in %d bytes", nodeno, n, len(blob))
			return 0
		}
		box := make([][2]float64, ndim)
		entries := 0
		for i := 0; i < n; i++ {
			base := 4 + i*cellSize
			id := int64(binary.BigEndian.Uint64(blob[base : base+8]))
			coords := make([]float64, 2*ndim)
			for k := range coords {
				off := base + 8 + 4*k
				coords[k] = rtreeCoord(tab.Module == "rtree_i32", binary.BigEndian.Uint32(blob[off:off+4]))
			}
			for dim := 0; dim < ndim; dim++ {
				lo, hi := coords[2*dim], coords[2*dim+1]
				if lo > hi {
					d.addf("rtreecheck: node %d cell %d dimension %d has a minimum greater than its maximum (%g > %g)", nodeno, i, dim, lo, hi)
				}
				if i == 0 {
					box[dim] = [2]float64{lo, hi}
				} else {
					if lo < box[dim][0] {
						box[dim][0] = lo
					}
					if hi > box[dim][1] {
						box[dim][1] = hi
					}
				}
			}
			if level > 0 {
				entries += walk(id, level-1, nil)
				continue
			}
			entries++
			if leaves[id] {
				d.addf("rtreecheck: rowid %d appears in two leaves", id)
			}
			leaves[id] = true
		}
		if parent != nil {
			for dim := 0; dim < ndim; dim++ {
				if box[dim][0] < (*parent)[dim][0] || box[dim][1] > (*parent)[dim][1] {
					d.addf("rtreecheck: node %d is not contained in its parent's box in dimension %d", nodeno, dim)
				}
			}
		}
		return entries
	}
	walk(1, depth, nil)
	// Unreachable nodes are not reported: the C library's rtreecheck walks from the
	// root and stops there, so a file it calls ok must be ok here too. The writer
	// must not leave one behind, which TestRTreeLeavesNoOrphanNodes checks.
	// Every entry must have a row in the rowid shadow table, and the other way
	// around: that is what keeps a query and a delete consistent.
	if rowidTab, err := db.tableLookup(tab.Name + "_rowid"); err == nil && rowidTab != nil {
		rows := make(map[int64]bool)
		if err := db.scanTable(rowidTab, func(rowid int64, vals []Value) error {
			if len(vals) > 0 && vals[0].Kind == KindInt {
				rows[vals[0].Int] = true
			} else {
				rows[rowid] = true
			}
			return nil
		}); err != nil {
			d.addf("rtreecheck: %v", err)
		}
		for id := range leaves {
			if !rows[id] {
				d.addf("rtreecheck: rowid %d is in the tree but not in %s_rowid", id, tab.Name)
			}
		}
		for id := range rows {
			if !leaves[id] {
				d.addf("rtreecheck: rowid %d is in %s_rowid but not in the tree", id, tab.Name)
			}
		}
	}
}

// rtreeCoord decodes one coordinate: a big-endian int32 for rtree_i32 and the bits
// of a big-endian float32 otherwise.
func rtreeCoord(integer bool, raw uint32) float64 {
	if integer {
		return float64(int32(raw))
	}
	return float64(math.Float32frombits(raw))
}
