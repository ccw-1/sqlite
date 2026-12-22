package sqlite

import (
	"encoding/binary"
	"math"
	"testing"
)

// How much of the record decode is the size of the Value struct? compactValue is the
// shape a pointer-free representation would need (kind, length, integer, real; text and
// blobs indexed into a shared arena), 24 bytes against Value's 48.
type compactValue struct {
	Kind uint8
	Len  uint32
	Int  int64
	F    float64
}

// buildRecord makes a payload with the given column shape: 0 integer, 1 real, 2 text of
// ten bytes.
func buildRecord(shape []byte) []byte {
	var types, body []byte
	for _, s := range shape {
		switch s {
		case 0:
			types = appendVarint(types, 6)
			var b [8]byte
			binary.BigEndian.PutUint64(b[:], uint64(int64(42)))
			body = append(body, b[:]...)
		case 1:
			types = appendVarint(types, 7)
			var b [8]byte
			binary.BigEndian.PutUint64(b[:], math.Float64bits(1.5))
			body = append(body, b[:]...)
		default:
			types = appendVarint(types, uint64(13+2*10))
			body = append(body, []byte("0123456789")...)
		}
	}
	hdr := len(types) + 1
	for varintLen(uint64(hdr))+len(types) != hdr {
		hdr = varintLen(uint64(hdr)) + len(types)
	}
	out := appendVarint(nil, uint64(hdr))
	out = append(out, types...)
	return append(out, body...)
}

// decodeCompact is the same loop as DecodeRecordInto writing the compact shape.
func decodeCompact(dst []compactValue, payload []byte) []compactValue {
	hdrLen64, n, _ := decodeVarint(payload)
	hdrLen := int(hdrLen64)
	vals := dst[:0]
	body := hdrLen
	for p := n; p < hdrLen; {
		st, sn, _ := decodeVarint(payload[p:])
		p += sn
		var size int64
		var kind Kind
		if st < uint64(len(serialTable)) {
			e := serialTable[st]
			size, kind = int64(e.size), Kind(e.kind)
		} else {
			size, kind = serialInfo(st)
		}
		v := compactValue{Kind: uint8(kind)}
		switch kind {
		case KindInt:
			v.Int = beInt(payload[body : body+int(size)])
		case KindFloat:
			v.F = math.Float64frombits(binary.BigEndian.Uint64(payload[body : body+int(size)]))
		case KindText, KindBlob:
			v.Len = uint32(size)
		}
		body += int(size)
		vals = append(vals, v)
	}
	return vals
}

func benchDecode(b *testing.B, shape []byte, compact bool) {
	payload := buildRecord(shape)
	b.ReportAllocs()
	b.ResetTimer()
	if compact {
		dst := make([]compactValue, 0, len(shape))
		for i := 0; i < b.N; i++ {
			dst = decodeCompact(dst, payload)
		}
		if len(dst) != len(shape) {
			b.Fatalf("%d values", len(dst))
		}
		return
	}
	dst := make([]Value, 0, len(shape))
	for i := 0; i < b.N; i++ {
		var err error
		dst, err = DecodeRecordInto(dst, payload)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeRecord48(b *testing.B) { benchDecode(b, sevenColumns, false) }
func BenchmarkDecodeRecord24(b *testing.B) { benchDecode(b, sevenColumns, true) }

// sevenColumns is an integer, a real and five short texts, the shape BenchmarkWideTableScan
// uses.
var sevenColumns = []byte{0, 0, 1, 2, 2, 2, 2}
