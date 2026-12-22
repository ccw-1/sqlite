package sqlite

// notSpaceTable marks every byte that is not a space.
var notSpaceTable = func() [256]byte {
	var t [256]byte
	for i := range t {
		if byte(i) != ' ' {
			t[i] = 1
		}
	}
	return t
}()

// trimLeftTable drops the leading bytes whose table entry is zero. Whole 256-byte
// blocks are trimmed with TRT where the architecture has it, and the short tail
// with a loop.
//
// The helper answers with the index of the first byte to keep, -1 when it scanned
// nothing (no such instruction), and minus the length plus one when every byte is
// droppable.
func trimLeftTable(s string, keep *[256]byte) string {
	n := 0
	if len(s) >= 256 {
		switch r := trimLeftTableBlocks(s, keep); {
		case r >= 0:
			n = r
		case r == -1:
			// No block scan: the loop below does all of it.
		default:
			return s[len(s):]
		}
	}
	for n < len(s) && keep[s[n]] == 0 {
		n++
	}
	return s[n:]
}

// trimSpace removes the leading and trailing spaces with the block scans.
func trimSpace(s string) string {
	return trimRightTable(trimLeftTable(s, &notSpaceTable), &notSpaceTable)
}

// trimRightSpace is trimRightTable for the RTRIM collation, which drops spaces.
func trimRightSpaceString(s string) string { return trimRightTable(s, &notSpaceTable) }

// trimRightTable drops the trailing bytes whose table entry is zero, so a table
// that marks the bytes to keep works for both paths: TRTR stops at the first
// non-zero function byte, and the tail loop below stops the same way. Whole
// 256-byte blocks go through TRTR where the architecture has it.
func trimRightTable(s string, keep *[256]byte) string {
	n := len(s)
	if n >= 256 {
		switch r := trimRightTableBlocks(s, keep); {
		case r >= 0:
			return s[:r]
		case r == -1:
			// No block scan: the loop below does all of it.
		default:
			return s[:0]
		}
	}
	for n > 0 && keep[s[n-1]] == 0 {
		n--
	}
	return s[:n]
}
