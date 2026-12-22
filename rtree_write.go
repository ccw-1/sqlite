package sqlite

import (
	"encoding/binary"
	"fmt"
	"math"
)

// Writing r-tree tables in SQLite's node format.
//
// A write reads every row of the tree, applies the change in memory and
// rebuilds a balanced tree bottom up. That keeps the invariants simple: every
// node except the root has a parent row, every leaf cell has a rowid mapping,
// and each parent cell is the bounding box of its child. SQLite reads such a
// tree directly. The cost of a write is linear in the number of rows, which is
// acceptable for the sizes an r-tree usually holds.

const rtreeNodeMaxCells = 51

// rtreeRow is one stored row: the rowid and its coordinate box.
type rtreeRow struct {
	rowid int64
	box   []float64
}

// rtreeCoordCodec converts coordinates to and from the node format.
type rtreeCoordCodec struct {
	ndim    int
	intMode bool
}

func (c rtreeCoordCodec) encode(v float64) uint32 {
	if c.intMode {
		n := int64(math.Trunc(v))
		if n > math.MaxInt32 {
			n = math.MaxInt32
		}
		if n < math.MinInt32 {
			n = math.MinInt32
		}
		return uint32(int32(n))
	}
	f := float32(v)
	if float64(f) > v {
		f = math.Nextafter32(f, float32(math.Inf(-1)))
	} else if float64(f) < v {
		f = math.Nextafter32(f, float32(math.Inf(1)))
	}
	return math.Float32bits(f)
}

func (c rtreeCoordCodec) decode(raw uint32) float64 {
	if c.intMode {
		return float64(int32(raw))
	}
	return float64(math.Float32frombits(raw))
}

// normalise rounds a box outward so the stored rectangle contains it.
func (c rtreeCoordCodec) normalise(box []float64) []float64 {
	out := make([]float64, len(box))
	for i := 0; i < len(box); i += 2 {
		out[i] = c.decode(c.encode(box[i]))
		out[i+1] = c.decode(c.encode(box[i+1]))
		if out[i] > out[i+1] {
			out[i], out[i+1] = out[i+1], out[i]
		}
	}
	return out
}

func rtreeCellSize(ndim int) int { return 8 + 8*ndim }

// rtreeNodeSize computes the node blob size the way SQLite does when it
// creates a table: a page minus 64 bytes, capped by the maximum cell count.
func rtreeNodeSize(pageSize, ndim int) int {
	size := pageSize - 64
	if max := 4 + rtreeCellSize(ndim)*rtreeNodeMaxCells; max < size {
		size = max
	}
	return size
}

// rtreeShadowCreateSQL returns the statements that create the shadow tables
// and the root node, matching the SQL C SQLite uses.
func rtreeShadowCreateSQL(name string, nodeSize int) []string {
	q := quoteIdent
	return []string{
		"CREATE TABLE " + q(name+"_rowid") + "(rowid INTEGER PRIMARY KEY, nodeno)",
		"CREATE TABLE " + q(name+"_node") + "(nodeno INTEGER PRIMARY KEY, data)",
		"CREATE TABLE " + q(name+"_parent") + "(nodeno INTEGER PRIMARY KEY, parentnode)",
		"INSERT INTO " + q(name+"_node") + " VALUES(1, zeroblob(" + fmt.Sprint(nodeSize) + "))",
	}
}

func rtreeEncodeNode(c rtreeCoordCodec, nodeSize, depth int, root bool, cells []rtreeRow) []byte {
	blob := make([]byte, nodeSize)
	binary.BigEndian.PutUint16(blob[2:4], uint16(len(cells)))
	if root {
		binary.BigEndian.PutUint16(blob[0:2], uint16(depth))
	}
	cellSize := rtreeCellSize(c.ndim)
	for i, cell := range cells {
		off := 4 + i*cellSize
		binary.BigEndian.PutUint64(blob[off:off+8], uint64(cell.rowid))
		for d := 0; d < c.ndim*2; d++ {
			binary.BigEndian.PutUint32(blob[off+8+4*d:], c.encode(cell.box[d]))
		}
	}
	return blob
}

func rtreeDecodeNode(c rtreeCoordCodec, blob []byte) ([]rtreeRow, error) {
	if len(blob) < 4 {
		return nil, corruptf("rtree node is truncated")
	}
	n := int(binary.BigEndian.Uint16(blob[2:4]))
	cellSize := rtreeCellSize(c.ndim)
	if 4+n*cellSize > len(blob) {
		return nil, corruptf("rtree node claims %d cells", n)
	}
	cells := make([]rtreeRow, 0, n)
	for i := 0; i < n; i++ {
		off := 4 + i*cellSize
		cell := rtreeRow{rowid: int64(binary.BigEndian.Uint64(blob[off : off+8])), box: make([]float64, c.ndim*2)}
		for d := 0; d < c.ndim*2; d++ {
			cell.box[d] = c.decode(binary.BigEndian.Uint32(blob[off+8+4*d:]))
		}
		cells = append(cells, cell)
	}
	return cells, nil
}

// rtreeTableCodec returns the coordinate codec of a table.
func rtreeTableCodec(tab *Table) (rtreeCoordCodec, error) {
	if len(tab.Columns) < 3 || (len(tab.Columns)-1)%2 != 0 {
		return rtreeCoordCodec{}, fmt.Errorf("%w: rtree columns", ErrSyntax)
	}
	return rtreeCoordCodec{ndim: (len(tab.Columns) - 1) / 2, intMode: tab.Module == "rtree_i32"}, nil
}

// rtreeReadRows loads every leaf row of a node-format r-tree inside a
// transaction.
func rtreeReadRows(t *Tx, tab *Table) ([]rtreeRow, error) {
	codec, err := rtreeTableCodec(tab)
	if err != nil {
		return nil, err
	}
	rows, err := t.Query("SELECT nodeno, data FROM " + quoteIdent(rtreeNodeShadowName(tab.Name)) + " ORDER BY nodeno")
	if err != nil {
		return nil, err
	}
	nodes := map[int64][]byte{}
	for rows.Next() {
		vals := rows.Values()
		if vals[1].Kind != KindBlob && vals[1].Kind != KindText {
			continue
		}
		nodes[vals[0].Int] = append([]byte(nil), vals[1].Bytes...)
	}
	rows.Close()
	root, ok := nodes[1]
	if !ok {
		return nil, corruptf("rtree has no root node")
	}
	depth := int(int16(binary.BigEndian.Uint16(root[0:2])))
	var out []rtreeRow
	var walk func(nodeno int64, level int) error
	walk = func(nodeno int64, level int) error {
		blob, ok := nodes[nodeno]
		if !ok {
			return corruptf("rtree node %d is missing", nodeno)
		}
		cells, err := rtreeDecodeNode(codec, blob)
		if err != nil {
			return err
		}
		for _, cell := range cells {
			if level > 0 {
				if err := walk(cell.rowid, level-1); err != nil {
					return err
				}
				continue
			}
			out = append(out, cell)
		}
		return nil
	}
	if err := walk(1, depth); err != nil {
		return nil, err
	}
	return out, nil
}

// rtreeBoxUnion computes the bounding box of two cells. A nil left side means
// "no box yet".
func rtreeBoxUnion(a, b []float64) []float64 {
	if a == nil {
		return b
	}
	out := make([]float64, len(a))
	for i := 0; i < len(a); i += 2 {
		out[i] = math.Min(a[i], b[i])
		out[i+1] = math.Max(a[i+1], b[i+1])
	}
	return out
}

func rtreeBoxOf(cells []rtreeRow) []float64 {
	var box []float64
	for _, c := range cells {
		box = rtreeBoxUnion(box, c.box)
	}
	return box
}

// rtBuildNode is one node of the tree being written.
type rtBuildNode struct {
	id     int64
	depth  int
	leaf   bool
	cells  []rtreeRow
	parent *rtBuildNode
}

// rtreeShadowFormat reports whether a table uses SQLite's node layout.
func (t *Tx) rtreeShadowFormat(tab *Table) bool {
	if tab == nil || !tab.Virtual || (tab.Module != "rtree" && tab.Module != "rtree_i32") {
		return false
	}
	return t.tables[foldName(rtreeNodeShadowName(tab.Name))] != nil
}

func (db *DB) rtreeShadowFormat(tab *Table) bool {
	if tab == nil || !tab.Virtual || (tab.Module != "rtree" && tab.Module != "rtree_i32") {
		return false
	}
	node, err := db.tableLookup(rtreeNodeShadowName(tab.Name))
	return err == nil && node != nil
}

// rtreeValueBox converts column values to a box.
func rtreeValueBox(codec rtreeCoordCodec, vals []Value) []float64 {
	box := make([]float64, codec.ndim*2)
	for d := 0; d < codec.ndim*2; d++ {
		v := Value{}
		if d+1 < len(vals) {
			v = vals[d+1]
		}
		f, err := valueFloat(v)
		if err != nil {
			f = 0
		}
		box[d] = f
	}
	return codec.normalise(box)
}

// rtreeRowValues renders a stored row as the virtual table's columns.
func rtreeRowValues(codec rtreeCoordCodec, row rtreeRow) []Value {
	vals := make([]Value, codec.ndim*2+1)
	vals[0] = Int(row.rowid)
	for d := 0; d < codec.ndim*2; d++ {
		if codec.intMode {
			vals[d+1] = Int(int64(row.box[d]))
		} else {
			vals[d+1] = Float(row.box[d])
		}
	}
	return vals
}

// execRtreeInsert handles INSERT INTO rtree VALUES (...) in node format.
func (t *Tx) execRtreeInsert(tab *Table, stmt string) (Result, bool, error) {
	plan, ok, err := parseInsertPlan(stmt)
	if err != nil || !ok {
		return Result{}, ok, err
	}
	codec, err := rtreeTableCodec(tab)
	if err != nil {
		return Result{}, true, err
	}
	tr, err := t.openRTree(tab)
	if err != nil {
		return Result{}, true, err
	}
	// A column list names the columns the values go to; a colum it does not name is
	// absent, which for the rowid means a fresh one is allocated.
	targets := make([]int, len(tab.Columns))
	for i := range targets {
		targets[i] = i
	}
	if len(plan.colNames) != 0 {
		targets = targets[:0]
		for _, name := range plan.colNames {
			ci := columnIndex(tab, name)
			if ci < 0 {
				return Result{}, true, fmt.Errorf("%w: no such column: %s", ErrNoTable, name)
			}
			targets = append(targets, ci)
		}
	}
	for _, exprRow := range plan.rows {
		if len(exprRow) != len(targets) {
			return Result{}, true, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(exprRow), len(targets))
		}
		vals := make([]Value, len(tab.Columns))
		for i, e := range exprRow {
			v, err := e.eval(0, nil)
			if err != nil {
				return Result{}, true, err
			}
			vals[targets[i]] = v
		}
		rowid := int64(0)
		if vals[0].Kind == KindInt {
			rowid = vals[0].Int
		} else {
			next, err := t.nextRtreeRowid(tab)
			if err != nil {
				return Result{}, true, err
			}
			rowid = next
		}
		if err := tr.insert(rowid, rtreeValueBox(codec, vals)); err != nil {
			return Result{}, true, err
		}
	}
	if err := tr.flush(); err != nil {
		return Result{}, true, err
	}
	return Result{RowsAffected: int64(len(plan.rows))}, true, nil
}

// nextRtreeRowid allocates the next rowid through the table's automatic rowid,
// which avoids scanning the rowid table.
func (t *Tx) nextRtreeRowid(tab *Table) (int64, error) {
	res, err := t.ExecArgs("INSERT INTO " + quoteIdent(tab.Name+"_rowid") + "(nodeno) VALUES(0)")
	if err != nil {
		return 0, err
	}
	return res.LastInsertRowid, nil
}

// execRtreeDeleteDML handles DELETE FROM rtree WHERE ... in node format.
func (t *Tx) execRtreeDeleteDML(tab *Table, stmt string) (Result, bool, error) {
	p, err := parseDelete(stmt)
	if err != nil {
		return Result{}, true, err
	}
	if err := p.resolve(tab); err != nil {
		return Result{}, true, err
	}
	codec, err := rtreeTableCodec(tab)
	if err != nil {
		return Result{}, true, err
	}
	rows, err := rtreeReadRows(t, tab)
	if err != nil {
		return Result{}, true, err
	}
	var victims []int64
	for _, row := range rows {
		if p.where == nil {
			victims = append(victims, row.rowid)
			continue
		}
		v, err := p.where.eval(row.rowid, rtreeRowValues(codec, row))
		if err != nil {
			return Result{}, true, err
		}
		if truth(v) {
			victims = append(victims, row.rowid)
		}
	}
	if len(victims) == 0 {
		return Result{}, true, nil
	}
	tr, err := t.openRTree(tab)
	if err != nil {
		return Result{}, true, err
	}
	for _, rowid := range victims {
		if err := tr.delete(rowid); err != nil {
			return Result{}, true, err
		}
	}
	if err := tr.flush(); err != nil {
		return Result{}, true, err
	}
	return Result{RowsAffected: int64(len(victims))}, true, nil
}

// execRtreeUpdateDML handles UPDATE rtree SET ... WHERE ... in node format.
func (t *Tx) execRtreeUpdateDML(tab *Table, stmt string) (Result, bool, error) {
	p, err := parseUpdate(stmt)
	if err != nil {
		return Result{}, true, err
	}
	if err := p.resolve(tab); err != nil {
		return Result{}, true, err
	}
	codec, err := rtreeTableCodec(tab)
	if err != nil {
		return Result{}, true, err
	}
	rows, err := rtreeReadRows(t, tab)
	if err != nil {
		return Result{}, true, err
	}
	type change struct {
		rowid int64
		box   []float64
	}
	var changes []change
	for _, row := range rows {
		vals := rtreeRowValues(codec, row)
		if p.where != nil {
			v, err := p.where.eval(row.rowid, vals)
			if err != nil {
				return Result{}, true, err
			}
			if !truth(v) {
				continue
			}
		}
		for _, set := range p.sets {
			if set.def || set.expr == nil {
				continue
			}
			v, err := set.expr.eval(row.rowid, vals)
			if err != nil {
				return Result{}, true, err
			}
			if set.idx >= 0 && set.idx < len(vals) {
				vals[set.idx] = v
			}
		}
		changes = append(changes, change{rowid: row.rowid, box: rtreeValueBox(codec, vals)})
	}
	if len(changes) == 0 {
		return Result{}, true, nil
	}
	tr, err := t.openRTree(tab)
	if err != nil {
		return Result{}, true, err
	}
	for _, c := range changes {
		if err := tr.delete(c.rowid); err != nil {
			return Result{}, true, err
		}
		if err := tr.insert(c.rowid, c.box); err != nil {
			return Result{}, true, err
		}
	}
	if err := tr.flush(); err != nil {
		return Result{}, true, err
	}
	return Result{RowsAffected: int64(len(changes))}, true, nil
}

// rtreeNodeDML runs an INSERT, UPDATE or DELETE against a node-format r-tree.
func (t *Tx) rtreeNodeDML(stmt string) (Result, bool, error) {
	name, _, _, ok := zipDMLTarget(stmt)
	if !ok {
		return Result{}, false, nil
	}
	tab := t.tables[foldName(name)]
	if !t.rtreeShadowFormat(tab) {
		return Result{}, false, nil
	}
	if expanded, err := expandSubqueries(stmt, func(inner string) (*Rows, error) { return t.Query(inner) }, false, nil); err != nil {
		return Result{}, true, err
	} else {
		stmt = expanded
	}
	i := skipSpace(stmt, 0)
	switch {
	case hasWordAt(stmt, i, "INSERT"):
		return t.execRtreeInsert(tab, stmt)
	case hasWordAt(stmt, i, "DELETE"):
		return t.execRtreeDeleteDML(tab, stmt)
	case hasWordAt(stmt, i, "UPDATE"):
		return t.execRtreeUpdateDML(tab, stmt)
	}
	return Result{}, false, nil
}

// rtreeNodeDML runs a statement in its own transaction.
func (db *DB) rtreeNodeDML(stmt string) (Result, bool, error) {
	name, _, _, ok := zipDMLTarget(stmt)
	if !ok {
		return Result{}, false, nil
	}
	tab, err := db.tableLookup(name)
	if err != nil || !db.rtreeShadowFormat(tab) {
		return Result{}, false, nil
	}
	// This dispatch runs before the statement reaches the ordinary DML path, which
	// is where a subquery in WHERE is expanded, so it is expanded here too: the
	// token parser the r-tree plan uses has no subquery grammar, and
	// DELETE FROM r WHERE id = (SELECT min(id) FROM r) was a syntax error.
	if expanded, err := expandSubqueries(stmt, func(inner string) (*Rows, error) { return db.Query(inner) }, false, nil); err != nil {
		return Result{}, true, err
	} else {
		stmt = expanded
	}
	if db.sqlTx != nil {
		return db.sqlTx.rtreeNodeDML(stmt)
	}
	tx, err := db.Begin()
	if err != nil {
		return Result{}, true, err
	}
	res, handled, err := tx.rtreeNodeDML(stmt)
	if err != nil || !handled {
		tx.Rollback()
		return Result{}, handled, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, true, err
	}
	return res, true, nil
}

// boxContains reports whether outer encloses inner.
func boxContains(outer, inner []float64) bool {
	for i := 0; i < len(outer); i += 2 {
		if inner[i] < outer[i] || inner[i+1] > outer[i+1] {
			return false
		}
	}
	return true
}

// boxArea multiplies the side lengths of a box.
func boxArea(b []float64) float64 {
	area := 1.0
	for i := 0; i < len(b); i += 2 {
		area *= b[i+1] - b[i]
	}
	return area
}

// boxesEqual compares two boxes coordinate by coordinate.
func boxesEqual(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
