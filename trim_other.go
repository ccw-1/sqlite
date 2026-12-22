//go:build !(zos && s390x)

package sqlite

// trimLeftTableBlocks trims no blocks on an architecture without TRT.
func trimLeftTableBlocks(s string, table *[256]byte) int { return -1 }

// trimRightTableBlocks trims no blocks on an architecture without TRTR.
func trimRightTableBlocks(s string, table *[256]byte) int { return -1 }
