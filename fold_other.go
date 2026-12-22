//go:build !(zos && s390x)

package sqlite

// translateBlocks translates no blocks on an architecture without the TR helper.
func translateBlocks(b []byte, table *[256]byte) int { return 0 }
