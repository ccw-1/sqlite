package sqlite

import (
	"encoding/binary"
	"fmt"
	"math"
	"sort"
)

// Incremental r-tree writes in SQLite's node format.
//
// The tree is loaded node by node along the path a change touches, modified in
// memory, and written back. A node that overflows is split in half along its
// widest dimension and the split propagates to its parent; inserting into the
// root that overflows adds a new root level. Deleting a row removes its cell
// and any node left empty, and collapses a root that has a single child.

type rtTree struct {
	t        *Tx
	tab      *Table
	codec    rtreeCoordCodec
	nodeSize int
	maxCells int
	nodes    map[int64]*rtNode
	dirty    map[int64]bool
	removed  map[int64]bool
	depth    int
}

type rtNode struct {
	id    int64
	depth int
	cells []rtCell
}

type rtCell struct {
	id  int64
	box []float64
}

func (t *Tx) openRTree(tab *Table) (*rtTree, error) {
	codec, err := rtreeTableCodec(tab)
	if err != nil {
		return nil, err
	}
	tr := &rtTree{
		t:       t,
		tab:     tab,
		codec:   codec,
		nodes:   map[int64]*rtNode{},
		dirty:   map[int64]bool{},
		removed: map[int64]bool{},
	}
	rows, err := t.Query("SELECT length(data), data FROM " + quoteIdent(rtreeNodeShadowName(tab.Name)) + " WHERE nodeno=1")
	if err != nil {
		return nil, err
	}
	if !rows.Next() {
		rows.Close()
		return nil, corruptf("rtree has no root node")
	}
	vals := rows.Values()
	rows.Close()
	if vals[0].Kind == KindInt {
		tr.nodeSize = int(vals[0].Int)
	}
	if tr.nodeSize < 4+rtreeCellSize(codec.ndim) {
		tr.nodeSize = rtreeNodeSize(t.db.pageSize, codec.ndim)
	}
	tr.maxCells = (tr.nodeSize - 4) / rtreeCellSize(codec.ndim)
	if tr.maxCells < 2 {
		return nil, fmt.Errorf("%w: rtree node size", ErrUnsupported)
	}
	blob := vals[1].Bytes
	if len(blob) >= 4 {
		tr.depth = int(int16(binary.BigEndian.Uint16(blob[0:2])))
	}
	return tr, nil
}

func (tr *rtTree) node(id int64) (*rtNode, error) {
	if n, ok := tr.nodes[id]; ok {
		return n, nil
	}
	rows, err := tr.t.Query("SELECT data FROM "+quoteIdent(rtreeNodeShadowName(tr.tab.Name))+" WHERE nodeno=?", id)
	if err != nil {
		return nil, err
	}
	if !rows.Next() {
		rows.Close()
		return nil, corruptf("rtree node %d is missing", id)
	}
	blob := rows.Values()[0].Bytes
	rows.Close()
	cells, err := rtreeDecodeNode(tr.codec, blob)
	if err != nil {
		return nil, err
	}
	n := &rtNode{id: id, cells: make([]rtCell, len(cells))}
	for i, c := range cells {
		n.cells[i] = rtCell{id: c.rowid, box: c.box}
	}
	if id == 1 {
		n.depth = tr.depth
	} else if len(blob) >= 4 {
		// Non-root nodes carry their parent's level minus one; the caller sets
		// the depth for new nodes. Infer it from the tree depth and the path
		// only when needed, so leave zero here.
	}
	tr.nodes[id] = n
	return n, nil
}

// newNode allocates a node id by inserting an empty blob with an automatic
// nodeno, so no scan of the node table is needed.
func (tr *rtTree) newNode(depth int) (*rtNode, error) {
	res, err := tr.t.ExecArgs("INSERT INTO "+quoteIdent(rtreeNodeShadowName(tr.tab.Name))+"(data) VALUES(?)", []byte{})
	if err != nil {
		return nil, err
	}
	n := &rtNode{id: res.LastInsertRowid, depth: depth}
	tr.nodes[n.id] = n
	tr.dirty[n.id] = true
	return n, nil
}

func (tr *rtTree) touch(n *rtNode) {
	tr.nodes[n.id] = n
	tr.dirty[n.id] = true
}

func (tr *rtTree) parentOf(id int64) (int64, error) {
	rows, err := tr.t.Query("SELECT parentnode FROM "+quoteIdent(tr.tab.Name+"_parent")+" WHERE nodeno=?", id)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		return 0, nil
	}
	v := rows.Values()[0]
	if v.Kind != KindInt {
		return 0, nil
	}
	return v.Int, nil
}

func (tr *rtTree) setParent(child, parent int64) error {
	_, err := tr.t.ExecArgs("INSERT OR REPLACE INTO "+quoteIdent(tr.tab.Name+"_parent")+"(nodeno, parentnode) VALUES(?,?)", child, parent)
	return err
}

func (tr *rtTree) setRowidRow(rowid, node int64) error {
	_, err := tr.t.ExecArgs("INSERT OR REPLACE INTO "+quoteIdent(tr.tab.Name+"_rowid")+"(rowid, nodeno) VALUES(?,?)", rowid, node)
	return err
}

func (tr *rtTree) dropRowidRow(rowid int64) error {
	_, err := tr.t.ExecArgs("DELETE FROM "+quoteIdent(tr.tab.Name+"_rowid")+" WHERE rowid=?", rowid)
	return err
}

func (tr *rtTree) nodeOfRowid(rowid int64) (int64, bool, error) {
	rows, err := tr.t.Query("SELECT nodeno FROM "+quoteIdent(tr.tab.Name+"_rowid")+" WHERE rowid=?", rowid)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return 0, false, nil
	}
	return rows.Values()[0].Int, true, nil
}

// flush writes the dirty nodes and removes the deleted ones.
func (tr *rtTree) flush() error {
	nodeName := quoteIdent(rtreeNodeShadowName(tr.tab.Name))
	for id := range tr.removed {
		if _, err := tr.t.ExecArgs("DELETE FROM "+nodeName+" WHERE nodeno=?", id); err != nil {
			return err
		}
		if _, err := tr.t.ExecArgs("DELETE FROM "+quoteIdent(tr.tab.Name+"_parent")+" WHERE nodeno=?", id); err != nil {
			return err
		}
	}
	for id, n := range tr.nodes {
		if !tr.dirty[id] || tr.removed[id] {
			continue
		}
		blob := rtreeEncodeNode(tr.codec, tr.nodeSize, tr.depth, id == 1, tr.cellsAsRows(n.cells))
		if _, err := tr.t.ExecArgs("UPDATE "+nodeName+" SET data=? WHERE nodeno=?", blob, id); err != nil {
			return err
		}
	}
	return nil
}

func (tr *rtTree) cellsAsRows(cells []rtCell) []rtreeRow {
	out := make([]rtreeRow, len(cells))
	for i, c := range cells {
		out[i] = rtreeRow{rowid: c.id, box: c.box}
	}
	return out
}

func rtCellBox(cells []rtCell) []float64 {
	var box []float64
	for _, c := range cells {
		box = rtreeBoxUnion(box, c.box)
	}
	return box
}

func rtCellIndex(n *rtNode, id int64) int {
	for i, c := range n.cells {
		if c.id == id {
			return i
		}
	}
	return -1
}

// choose walks from the root to the leaf for box, returning the node and the
// path of node ids.
func (tr *rtTree) choose(box []float64) (*rtNode, []int64, error) {
	node, err := tr.node(1)
	if err != nil {
		return nil, nil, err
	}
	path := []int64{1}
	for level := tr.depth; level > 0; level-- {
		best := -1
		bestArea := math.Inf(1)
		bestGrowth := math.Inf(1)
		for i, c := range node.cells {
			if boxContains(c.box, box) {
				area := boxArea(c.box)
				if area < bestArea {
					best, bestArea = i, area
				}
			}
		}
		if best < 0 {
			for i, c := range node.cells {
				area := boxArea(c.box)
				growth := boxArea(rtreeBoxUnion(c.box, box)) - area
				if growth < bestGrowth || growth == bestGrowth && area < bestArea {
					best, bestGrowth, bestArea = i, growth, area
				}
			}
		}
		if best < 0 {
			return nil, nil, corruptf("rtree node %d has no children", node.id)
		}
		node, err = tr.node(node.cells[best].id)
		if err != nil {
			return nil, nil, err
		}
		path = append(path, node.id)
	}
	return node, path, nil
}

// remapContents points the rowid or parent rows of a node's cells at it.
func (tr *rtTree) remapContents(n *rtNode) error {
	if n.depth == 0 {
		for _, c := range n.cells {
			if err := tr.setRowidRow(c.id, n.id); err != nil {
				return err
			}
		}
		return nil
	}
	for _, c := range n.cells {
		if err := tr.setParent(c.id, n.id); err != nil {
			return err
		}
	}
	return nil
}

// fixBoxes walks up from node, tightening each parent cell.
func (tr *rtTree) fixBoxes(id int64) error {
	for id != 1 {
		parentID, err := tr.parentOf(id)
		if err != nil {
			return err
		}
		if parentID == 0 {
			return nil
		}
		child, err := tr.node(id)
		if err != nil {
			return err
		}
		parent, err := tr.node(parentID)
		if err != nil {
			return err
		}
		pos := rtCellIndex(parent, id)
		if pos < 0 {
			return nil
		}
		box := rtCellBox(child.cells)
		if box == nil {
			return nil
		}
		if boxesEqual(parent.cells[pos].box, box) {
			return nil
		}
		parent.cells[pos].box = box
		tr.touch(parent)
		id = parentID
	}
	return nil
}

// split halves a node that holds one cell too many. The caller links the new
// node into the parent.
func (tr *rtTree) split(n *rtNode) (*rtNode, error) {
	cells := append([]rtCell(nil), n.cells...)
	union := rtCellBox(cells)
	widest, width := 0, math.Inf(-1)
	for d := 0; d < tr.codec.ndim*2; d += 2 {
		if w := union[d+1] - union[d]; w > width {
			widest, width = d, w
		}
	}
	sort.SliceStable(cells, func(i, j int) bool {
		if cells[i].box[widest] != cells[j].box[widest] {
			return cells[i].box[widest] < cells[j].box[widest]
		}
		return cells[i].box[widest+1] < cells[j].box[widest+1]
	})
	half := len(cells) / 2
	other, err := tr.newNode(n.depth)
	if err != nil {
		return nil, err
	}
	other.cells = append([]rtCell(nil), cells[half:]...)
	n.cells = cells[:half]
	tr.touch(n)
	return other, nil
}

// insert adds a rowid and its box to the tree.
func (tr *rtTree) insert(rowid int64, box []float64) error {
	leaf, path, err := tr.choose(box)
	if err != nil {
		return err
	}
	leaf.cells = append(leaf.cells, rtCell{id: rowid, box: box})
	tr.touch(leaf)
	if err := tr.setRowidRow(rowid, leaf.id); err != nil {
		return err
	}
	node := leaf
	for len(node.cells) > tr.maxCells {
		other, err := tr.split(node)
		if err != nil {
			return err
		}
		if node.id == 1 {
			// Grow the tree: node 1 becomes a new root above both halves.
			left, err := tr.newNode(node.depth)
			if err != nil {
				return err
			}
			right, err := tr.newNode(node.depth)
			if err != nil {
				return err
			}
			left.cells = append([]rtCell(nil), node.cells...)
			right.cells = append([]rtCell(nil), other.cells...)
			// The half node that split returned is not used: the two halves above
			// are fresh nodes. Mark it removed, or its empty row stays in the node
			// table for ever as an unreachable node.
			tr.removed[other.id] = true
			delete(tr.nodes, other.id)
			delete(tr.dirty, other.id)
			tr.depth++
			node.depth = tr.depth
			node.cells = []rtCell{{id: left.id, box: rtCellBox(left.cells)}, {id: right.id, box: rtCellBox(right.cells)}}
			tr.touch(node)
			if err := tr.setParent(left.id, 1); err != nil {
				return err
			}
			if err := tr.setParent(right.id, 1); err != nil {
				return err
			}
			if err := tr.remapContents(left); err != nil {
				return err
			}
			if err := tr.remapContents(right); err != nil {
				return err
			}
			path = []int64{1}
			break
		}
		parentID, err := tr.parentOf(node.id)
		if err != nil {
			return err
		}
		if parentID == 0 {
			return corruptf("rtree node %d has no parent", node.id)
		}
		if err := tr.setParent(other.id, parentID); err != nil {
			return err
		}
		if err := tr.remapContents(other); err != nil {
			return err
		}
		parent, err := tr.node(parentID)
		if err != nil {
			return err
		}
		if pos := rtCellIndex(parent, node.id); pos >= 0 {
			parent.cells[pos].box = rtCellBox(node.cells)
		} else {
			parent.cells = append(parent.cells, rtCell{id: node.id, box: rtCellBox(node.cells)})
		}
		parent.cells = append(parent.cells, rtCell{id: other.id, box: rtCellBox(other.cells)})
		tr.touch(parent)
		if len(path) > 1 {
			path = path[:len(path)-1]
		}
		node = parent
	}
	return tr.fixBoxes(path[len(path)-1])
}

// delete removes a rowid from the tree.
func (tr *rtTree) delete(rowid int64) error {
	leafID, ok, err := tr.nodeOfRowid(rowid)
	if err != nil || !ok {
		return err
	}
	leaf, err := tr.node(leafID)
	if err != nil {
		return err
	}
	pos := rtCellIndex(leaf, rowid)
	if pos < 0 {
		return corruptf("rtree rowid %d is not in node %d", rowid, leafID)
	}
	leaf.cells = append(leaf.cells[:pos], leaf.cells[pos+1:]...)
	tr.touch(leaf)
	if err := tr.dropRowidRow(rowid); err != nil {
		return err
	}
	// Remove nodes left empty, deepest first.
	id := leaf.id
	for id != 1 && len(tr.nodes[id].cells) == 0 {
		parentID, err := tr.parentOf(id)
		if err != nil {
			return err
		}
		if parentID == 0 {
			break
		}
		parent, err := tr.node(parentID)
		if err != nil {
			return err
		}
		if pos := rtCellIndex(parent, id); pos >= 0 {
			parent.cells = append(parent.cells[:pos], parent.cells[pos+1:]...)
			tr.touch(parent)
		}
		tr.removed[id] = true
		delete(tr.dirty, id)
		delete(tr.nodes, id)
		id = parentID
	}
	// Collapse a root with one child.
	root, err := tr.node(1)
	if err != nil {
		return err
	}
	for tr.depth > 0 && len(root.cells) == 1 {
		child, err := tr.node(root.cells[0].id)
		if err != nil {
			return err
		}
		root.cells = append([]rtCell(nil), child.cells...)
		tr.depth = tr.depth - 1
		tr.touch(root)
		tr.removed[child.id] = true
		delete(tr.dirty, child.id)
		delete(tr.nodes, child.id)
		if err := tr.remapContents(root); err != nil {
			return err
		}
	}
	return tr.fixBoxes(1)
}
