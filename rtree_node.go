package sqlite

import (
	"encoding/binary"
	"fmt"
	"math"
	"strings"
)

// Reading r-tree tables written by SQLite.
//
// SQLite stores an r-tree in three shadow tables and keeps each node in a
// blob: the root starts with the tree depth, every node then has a 16-bit
// entry count, and each entry is an 8-byte integer (a rowid on a leaf, a child
// node number above it) followed by coordinate pairs. This engine's own rtree
// module stores a flat shadow table instead; a database from C SQLite is read
// through the node blobs.

func rtreeNodeShadowName(name string) string { return name + "_node" }

// rtreeNodeRelation builds the rows of an rtree table stored in SQLite's node
// format.
func (db *DB) rtreeNodeRelation(tab *Table) ([]string, [][]Value, error) {
	node, err := db.tableLookup(rtreeNodeShadowName(tab.Name))
	if err != nil || node == nil {
		return nil, nil, fmt.Errorf("%w: %s", ErrNoTable, rtreeNodeShadowName(tab.Name))
	}
	for _, c := range tab.Columns {
		if strings.HasPrefix(c.Name, "+") {
			return nil, nil, fmt.Errorf("%w: rtree auxiliary columns", ErrUnsupported)
		}
	}
	if len(tab.Columns) < 3 || (len(tab.Columns)-1)%2 != 0 {
		return nil, nil, fmt.Errorf("%w: rtree columns", ErrSyntax)
	}
	ndim := (len(tab.Columns) - 1) / 2
	cellSize := 8 + 8*ndim
	nodes := map[int64][]byte{}
	var depth int64 = -1
	if err := db.scanTable(node, func(rowid int64, vals []Value) error {
		var blob []byte
		if len(vals) > 1 && vals[1].Kind == KindBlob {
			blob = vals[1].Bytes
		} else {
			return corruptf("rtree node %d has no blob", rowid)
		}
		nodes[rowid] = append([]byte(nil), blob...)
		return nil
	}); err != nil {
		return nil, nil, err
	}
	root, ok := nodes[1]
	if !ok {
		return nil, nil, corruptf("rtree has no root node")
	}
	depth = int64(int16(binary.BigEndian.Uint16(root[0:2])))
	names := make([]string, len(tab.Columns))
	for i, c := range tab.Columns {
		names[i] = c.Name
	}
	integer := tab.Module == "rtree_i32"
	var rows [][]Value
	var walk func(nodeno int64, level int64) error
	walk = func(nodeno int64, level int64) error {
		blob, ok := nodes[nodeno]
		if !ok {
			return corruptf("rtree node %d is missing", nodeno)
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
			id := int64(binary.BigEndian.Uint64(blob[base : base+8]))
			if level > 0 {
				if err := walk(id, level-1); err != nil {
					return err
				}
				continue
			}
			row := make([]Value, len(tab.Columns))
			row[0] = Int(id)
			for d := 0; d < ndim*2; d++ {
				off := base + 8 + 4*d
				raw := binary.BigEndian.Uint32(blob[off : off+4])
				if integer {
					row[1+d] = Int(int64(int32(raw)))
				} else {
					row[1+d] = Float(float64(math.Float32frombits(raw)))
				}
			}
			rows = append(rows, row)
		}
		return nil
	}
	if err := walk(1, depth); err != nil {
		return nil, nil, err
	}
	return names, rows, nil
}
