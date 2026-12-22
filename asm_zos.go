//go:build zos && s390x

package sqlite

// The block helpers live in fold_zos_s390x.s and trim_zos_s390x.s. A declaration
// without a body needs the directive for the z/OS toolchain to resolve the symbol
// from the assembly file.

//go:noescape
func translateBlocks(b []byte, table *[256]byte) int

//go:noescape
func trimLeftTableBlocks(s string, table *[256]byte) int

//go:noescape
func trimRightTableBlocks(s string, table *[256]byte) int
