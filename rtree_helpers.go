package sqlite

// rtreenode() and rtreedepth(), the C library's r-tree analysis functions.
//
// Both take a node blob rather than a table name, which is why rtreenode('rt', 1) and
// rtreedepth('rt') answer nothing or an error in the C library too:
//
//	SELECT rtreenode(2, data) FROM rt_node;            -- 2 dimensions, node blob
//	SELECT rtreedepth(data) FROM rt_node WHERE nodeno=1;
//
// rtreenode returns one "{rowid c1 c2 ...}" group per cell, space separated, which is the
// form its documentation calls a Tcl list. rtreedepth returns the depth field of the blob's
// two-byte header, and is meant for the root node, where it holds the tree's depth.

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// rtreenodeFunc formats one r-tree node.
func rtreenodeFunc(args []Value) (Value, error) {
	if len(args) != 2 {
		return Value{}, fmt.Errorf("%w: wrong number of arguments to function rtreenode()", ErrSyntax)
	}
	ndim, err := valueInt(args[0])
	if err != nil || ndim < 1 || ndim > 5 {
		// The C library answers NULL for a dimension count outside 1..5.
		return Null(), nil
	}
	blob := funcBytes(args[1])
	if len(blob) < 4 {
		return Null(), nil
	}
	cellSize := 8 + 8*int(ndim)
	ncell := int(int16(binary.BigEndian.Uint16(blob[2:4])))
	if ncell < 0 || 4+ncell*cellSize > len(blob) {
		return Null(), nil
	}
	var b strings.Builder
	for i := 0; i < ncell; i++ {
		base := 4 + i*cellSize
		if i > 0 {
			b.WriteByte(' ')
		}
		rowid := int64(binary.BigEndian.Uint64(blob[base : base+8]))
		b.WriteByte('{')
		b.WriteString(strconv.FormatInt(rowid, 10))
		for k := 0; k < int(ndim)*2; k++ {
			off := base + 8 + 4*k
			f := math.Float32frombits(binary.BigEndian.Uint32(blob[off : off+4]))
			b.WriteByte(' ')
			b.WriteString(formatRTReeCoord(f))
		}
		b.WriteByte('}')
	}
	return Text(b.String()), nil
}

// formatRTReeCoord prints a coordinate the way the C library's %g does for a real value: the
// shortest form that reads back as the same value.
func formatRTReeCoord(f float32) string {
	v := float64(f)
	if v == math.Trunc(v) && math.Abs(v) < 1e16 {
		// %g prints an integral value without a decimal point or an exponent.
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'g', -1, 32)
}

// rtreedepthFunc returns the depth field of an r-tree node blob.
func rtreedepthFunc(args []Value) (Value, error) {
	if len(args) != 1 {
		return Value{}, fmt.Errorf("%w: wrong number of arguments to function rtreedepth()", ErrSyntax)
	}
	if args[0].Kind != KindBlob || len(args[0].Bytes) < 2 {
		return Value{}, fmt.Errorf("Invalid argument to rtreedepth()")
	}
	return Int(int64(int16(binary.BigEndian.Uint16(args[0].Bytes[0:2])))), nil
}
