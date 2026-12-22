package sqlite

import (
	"encoding/binary"
	"math"
	"unicode/utf16"
)

// Kind is a storage class.
type Kind uint8

const (
	KindNull Kind = iota
	KindInt
	KindFloat
	KindText
	KindBlob
)

func (k Kind) String() string {
	switch k {
	case KindNull:
		return "null"
	case KindInt:
		return "integer"
	case KindFloat:
		return "real"
	case KindText:
		return "text"
	case KindBlob:
		return "blob"
	}
	return "unknown"
}

// Value is one column value. Bytes aliases the decoded record for text and
// blob, so it stays valid only while the record is alive. NULL and the
// integer literals 0 and 1 use no bytes at all.
type Value struct {
	Kind  Kind
	Int   int64
	Float float64
	Bytes []byte
}

// IsNull reports a NULL value.
func (v Value) IsNull() bool { return v.Kind == KindNull }

// Text decodes a text value to a Go string using the database encoding.
func (v Value) Text(enc TextEncoding) string {
	if v.Kind != KindText {
		return ""
	}
	return decodeText(v.Bytes, enc)
}

// decodeText converts stored text bytes to UTF-8.
func decodeText(b []byte, enc TextEncoding) string {
	switch enc {
	case EncUTF16LE, EncUTF16BE:
		var order binary.ByteOrder = binary.LittleEndian
		if enc == EncUTF16BE {
			order = binary.BigEndian
		}
		u := make([]uint16, 0, len(b)/2)
		for i := 0; i+1 < len(b); i += 2 {
			u = append(u, order.Uint16(b[i:i+2]))
		}
		return string(utf16.Decode(u))
	}
	return string(b)
}

// decodeVarint reads a SQLite variable-length integer of 1 to 9 bytes.
// The ninth byte contributes a full 8 bits, so the result is a uint64.
func decodeVarint(b []byte) (val uint64, n int, ok bool) {
	var v uint64
	for i := 0; i < 9; i++ {
		if i >= len(b) {
			return 0, 0, false
		}
		c := b[i]
		if i == 8 {
			return (v << 8) | uint64(c), 9, true
		}
		v = (v << 7) | uint64(c&0x7f)
		if c&0x80 == 0 {
			return v, i + 1, true
		}
	}
	return 0, 0, false
}

// serialTable holds the body size and storage class of the serial types below 12,
// which is every type but a text or blob value, so decoding a row of numbers and
// NULLs does not branch through a switch per column.
var serialTable = [12]struct {
	size int8
	kind uint8
}{
	{0, uint8(KindNull)}, {1, uint8(KindInt)}, {2, uint8(KindInt)}, {3, uint8(KindInt)},
	{4, uint8(KindInt)}, {6, uint8(KindInt)}, {8, uint8(KindInt)}, {8, uint8(KindFloat)},
	{0, uint8(KindInt)}, {0, uint8(KindInt)}, {0, uint8(KindNull)}, {0, uint8(KindNull)},
}

// serialInfo returns the body size and storage class of a serial type.
// Serial types 10 and 11 are reserved and never appear in a valid file;
// they are reported as NULL so a corrupt record cannot produce a bogus value.
// The size is int64 because a hostile serial type can encode a length near
// 2^63, which must not overflow the bounds check.
func serialInfo(st uint64) (size int64, kind Kind) {
	switch st {
	case 0:
		return 0, KindNull
	case 1:
		return 1, KindInt
	case 2:
		return 2, KindInt
	case 3:
		return 3, KindInt
	case 4:
		return 4, KindInt
	case 5:
		return 6, KindInt
	case 6:
		return 8, KindInt
	case 7:
		return 8, KindFloat
	case 8, 9:
		return 0, KindInt
	case 10, 11:
		return 0, KindNull
	}
	if st%2 == 0 {
		return int64((st - 12) / 2), KindBlob
	}
	return int64((st - 13) / 2), KindText
}

// DecodeRecord decodes a record (a b-tree payload) into column values.
// The returned Values alias payload.
func DecodeRecord(payload []byte) ([]Value, error) {
	return DecodeRecordInto(nil, payload)
}

// DecodeRecordInto is DecodeRecord appending to dst, which lets a caller that
// decodes row after row reuse one slice.
func DecodeRecordInto(dst []Value, payload []byte) ([]Value, error) {
	hdrLen64, n, ok := decodeVarint(payload)
	if !ok {
		return nil, errf("record: truncated header length")
	}
	hdrLen := int(hdrLen64)
	if hdrLen < n || hdrLen > len(payload) {
		return nil, errf("record: header length %d outside payload of %d bytes", hdrLen, len(payload))
	}
	// No separate pass counts the serial types: the slice grows when the caller's buffer
	// is too small, and a second varint scan of the header cost as much as the decode of a
	// wide row.
	//
	// Each value's fields are written in place rather than through a composite literal. A
	// composite literal is a value, so the compiler zeroes the whole 48-byte struct (three
	// 16-byte vector stores), fills the named fields and then copies it into the slice:
	// per column that was about 3.5 ns of a 9 ns decode. Writing the destination slot
	// directly leaves the fields a kind does not use as they were, which is safe because
	// every reader dispatches on Kind first (Int for KindInt, Float for KindFloat, Bytes for
	// KindText and KindBlob). A stale Bytes therefore keeps one earlier page slice alive per
	// numeric column, and the page cache holds that page anyway.
	if cap(dst) == 0 {
		dst = make([]Value, 0, 8)
	}
	vals := dst[:0]
	body := hdrLen
	p := n
	for p < hdrLen {
		st := uint64(payload[p])
		sn := 1
		if st >= 0x80 {
			var ok bool
			st, sn, ok = decodeVarint(payload[p:])
			if !ok {
				return nil, errf("record: truncated serial type")
			}
		}
		p += sn
		var size int64
		var kind Kind
		if st < uint64(len(serialTable)) {
			e := serialTable[st]
			size, kind = int64(e.size), Kind(e.kind)
		} else {
			size, kind = serialInfo(st)
		}
		if size < 0 || size > int64(len(payload)-body) {
			return nil, errf("record: value of %d bytes runs past payload end", size)
		}
		// Grow by exactly one: append already extends the length, so extending again here
		// would leave an unwritten value behind, one per capacity boundary. That phantom
		// value was decoded into the row, re-encoded by an UPDATE, and written to the file:
		// a table with nine or more columns gained a column of NULLs.
		if len(vals) == cap(vals) {
			vals = append(vals, Value{})
		} else {
			vals = vals[:len(vals)+1]
		}
		v := &vals[len(vals)-1]
		v.Kind = kind
		switch kind {
		case KindInt:
			switch st {
			case 8:
				v.Int = 0
			case 9:
				v.Int = 1
			default:
				v.Int = beInt(payload[body : body+int(size)])
			}
		case KindFloat:
			v.Float = math.Float64frombits(binary.BigEndian.Uint64(payload[body : body+int(size)]))
		case KindText, KindBlob:
			v.Bytes = payload[body : body+int(size)]
		}
		body += int(size)
	}
	return vals, nil
}

// beInt sign-extends a big-endian two's complement integer of 1, 2, 3, 4, 6
// or 8 bytes.
func beInt(b []byte) int64 {
	var u uint64
	if len(b) == 6 {
		u = uint64(b[0])<<40 | uint64(b[1])<<32 | uint64(b[2])<<24 |
			uint64(b[3])<<16 | uint64(b[4])<<8 | uint64(b[5])
		if b[0]&0x80 != 0 {
			u |= 0xffff << 48
		}
		return int64(u)
	}
	for _, c := range b {
		u = u<<8 | uint64(c)
	}
	shift := uint(64 - 8*len(b))
	return int64(u<<shift) >> shift
}

// DecodeRecordIndices decodes only the requested record columns. indices must be
// sorted and unique. It returns the decoded values and the record's total column
// count, so a caller can fall back when the record does not match the schema.
func DecodeRecordIndices(dst []Value, payload []byte, indices []int) ([]Value, int, error) {
	hdrLen64, n, ok := decodeVarint(payload)
	if !ok {
		return nil, 0, errf("record: truncated header length")
	}
	hdrLen := int(hdrLen64)
	if hdrLen < n || hdrLen > len(payload) {
		return nil, 0, errf("record: header length %d outside payload of %d bytes", hdrLen, len(payload))
	}
	if cap(dst) == 0 {
		dst = make([]Value, 0, len(indices))
	}
	vals := dst[:0]
	body := hdrLen
	p := n
	col := 0
	target := 0
	for p < hdrLen {
		st := uint64(payload[p])
		sn := 1
		if st >= 0x80 {
			var ok bool
			st, sn, ok = decodeVarint(payload[p:])
			if !ok {
				return nil, 0, errf("record: truncated serial type")
			}
		}
		p += sn
		var size int64
		var kind Kind
		if st < uint64(len(serialTable)) {
			e := serialTable[st]
			size, kind = int64(e.size), Kind(e.kind)
		} else {
			size, kind = serialInfo(st)
		}
		if size < 0 || size > int64(len(payload)-body) {
			return nil, 0, errf("record: value of %d bytes runs past payload end", size)
		}
		if target < len(indices) && col == indices[target] {
			if len(vals) == cap(vals) {
				vals = append(vals, Value{})
			} else {
				vals = vals[:len(vals)+1]
			}
			v := &vals[len(vals)-1]
			v.Kind = kind
			switch kind {
			case KindInt:
				switch st {
				case 8:
					v.Int = 0
				case 9:
					v.Int = 1
				default:
					v.Int = beInt(payload[body : body+int(size)])
				}
			case KindFloat:
				v.Float = math.Float64frombits(binary.BigEndian.Uint64(payload[body : body+int(size)]))
			case KindText, KindBlob:
				v.Bytes = payload[body : body+int(size)]
			}
			target++
		}
		body += int(size)
		col++
	}
	return vals, col, nil
}
