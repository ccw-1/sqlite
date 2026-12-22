package sqlite

// foldTable maps each byte to its ASCII lower-case form, which is the table the
// TR-based translator uses and the reference the portable loops agree with.
var foldTable = func() [256]byte {
	var t [256]byte
	for i := range t {
		t[i] = foldByte(byte(i))
	}
	return t
}()

// upperTable maps each byte to its ASCII upper-case form.
var upperTable = func() [256]byte {
	var t [256]byte
	for i := range t {
		t[i] = upperByte(byte(i))
	}
	return t
}()

func foldByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func upperByte(b byte) byte {
	if b >= 'a' && b <= 'z' {
		return b - ('a' - 'A')
	}
	return b
}

// translateInPlace maps every byte of b through table. The TR helper translates
// whole 256-byte blocks and then one EXECUTE for the tail; on an architecture
// without TR it translates nothing and the portable loop does the work.
func translateInPlace(b []byte, table *[256]byte) {
	n := translateBlocks(b, table)
	for ; n < len(b); n++ {
		b[n] = table[b[n]]
	}
}

// foldASCIIInPlace lower-cases the ASCII letters in b.
func foldASCIIInPlace(b []byte) { translateInPlace(b, &foldTable) }

// upperASCIIInPlace upper-cases the ASCII letters in b.
func upperASCIIInPlace(b []byte) { translateInPlace(b, &upperTable) }

// blockTranslate reports whether translateInPlace can map a whole block, which
// decides whether a NOCASE comparison folds into buffers or compares byte by byte.
var blockTranslate = translateBlocks(make([]byte, 1), &foldTable) == 1

// foldASCIIGo is the portable folder, kept so a benchmark can compare it with
// the TR path on the same binary.
func foldASCIIGo(b []byte) {
	for i := range b {
		b[i] = foldByte(b[i])
	}
}

// upperASCIIGo is the portable upper-caser for the same comparison.
func upperASCIIGo(b []byte) {
	for i := range b {
		b[i] = upperByte(b[i])
	}
}
