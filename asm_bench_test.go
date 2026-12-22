package sqlite

import (
	"bytes"
	"testing"
)

// The block helpers are compared with the portable loops in the same binary, so the
// numbers are an A/B of the instruction rather than of two builds.

var asmBenchInput = func() []byte {
	b := make([]byte, 1024)
	for i := range b {
		if i%3 == 0 {
			b[i] = byte('A' + i%26)
		} else {
			b[i] = byte('a' + i%26)
		}
	}
	return b
}()

func benchTranslate(b *testing.B, n int, block bool) {
	base := asmBenchInput[:n]
	buf := make([]byte, n)
	b.SetBytes(int64(n))
	for i := 0; i < b.N; i++ {
		copy(buf, base)
		if block {
			foldASCIIInPlace(buf)
		} else {
			foldASCIIGo(buf)
		}
	}
}

func BenchmarkFoldASCIITranslate(b *testing.B) {
	for _, n := range []int{64, 256, 1024} {
		b.Run("loop/"+itoa(n), func(b *testing.B) { benchTranslate(b, n, false) })
		b.Run("block/"+itoa(n), func(b *testing.B) { benchTranslate(b, n, true) })
	}
}

func BenchmarkUpperASCII(b *testing.B) {
	for _, n := range []int{64, 256, 1024} {
		buf := make([]byte, n)
		copy(buf, asmBenchInput[:n])
		b.Run("loop/"+itoa(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				upperASCIIGo(buf)
			}
		})
		b.Run("block/"+itoa(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				upperASCIIInPlace(buf)
			}
		})
	}
}

func BenchmarkCompareFoldASCII(b *testing.B) {
	base := make([]byte, 256)
	copy(base, "SELECT * FROM SomeTable WHERE Name = 'Value' AND Other = 'Thing' ")
	for i := 7; i < len(base); i++ {
		base[i] = byte('a' + i%26)
	}
	for _, n := range []int{16, 32, 64, 256} {
		a := base[:n]
		c := make([]byte, n)
		copy(c, a)
		for i := range c {
			c[i] = foldByte(c[i])
		}
		b.Run("loop/"+itoa(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if compareFoldASCII(a, c) != 0 {
					b.Fatal("mismatch")
				}
			}
		})
		b.Run("block/"+itoa(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if compareFoldASCIIBlock(a, c) != 0 {
					b.Fatal("mismatch")
				}
			}
		})
	}
}

// compareFoldASCIIBlock is the buffered comparison that was tried and not kept, so
// the benchmark can show why: folding both operands and comparing blocks saves
// nothing at the lengths a key has.
const foldCompareLimit = 256

func compareFoldASCIIBlock(a, b []byte) int {
	var abuf, bbuf [foldCompareLimit]byte
	ap := abuf[:len(a)]
	copy(ap, a)
	translateInPlace(ap, &foldTable)
	bp := bbuf[:len(b)]
	copy(bp, b)
	translateInPlace(bp, &foldTable)
	return bytes.Compare(ap, bp)
}

func itoa(n int) string {
	switch n {
	case 16:
		return "16"
	case 32:
		return "32"
	case 64:
		return "64"
	case 256:
		return "256"
	default:
		return "1024"
	}
}

var _ = bytes.Compare
