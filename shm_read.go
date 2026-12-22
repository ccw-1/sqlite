package sqlite

import (
	"encoding/binary"
	"fmt"
)

// The write-ahead-log index the C library publishes next to a WAL database.
//
// A "-shm" file starts with a 136-byte header, and the rest is 32 KB pages that hold a page map
// and a hash table for a block of WAL frames. The header is a memory-mapped C structure, so its
// integers use the byte order of the host that wrote it; a reader uses the same order. The
// checksum is the WAL checksum over the header's first 40 bytes with native-order 32-bit words.
//
// This file only reads the region. It does not map it, lock it, or write it; those are the steps
// that replace <db>-wal.idx and the whole-file lock, and they need the fixture in
// TestSHMRegionLayout to stay exact.

const (
	walIndexHeaderSize = 136
	walIndexPageSize   = 32768
	walIndexVersion    = 3007000
	walHashTableOffset = 16384
	walHashSlots       = 8192
	walHashPageFrames  = 4096 // HASHTABLE_NPAGE
	walFirstPageFrames = 4062 // HASHTABLE_NPAGE_ONE
)

// walIndexHeader is one copy of the 48-byte header at the start of the region.
type walIndexHeader struct {
	Version     uint32
	Change      uint32
	IsInit      bool
	BigEndCksum bool
	PageSize    uint32
	MXFrame     uint32
	NPage       uint32
	FrameCksum  [2]uint32
	Salt        [2]uint32
	Cksum       [2]uint32
}

// walIndexChecksum is the WAL checksum over native 32-bit words, which is how the C library
// checksums the wal-index header regardless of the WAL's own byte order.
func walIndexChecksum(b []byte) (uint32, uint32) {
	var s1, s2 uint32
	for i := 0; i+8 <= len(b); i += 8 {
		s1 += binary.NativeEndian.Uint32(b[i:i+4]) + s2
		s2 += binary.NativeEndian.Uint32(b[i+4:i+8]) + s1
	}
	return s1, s2
}

// parseWALIndexHeader validates the two header copies and their checksum, which is the part a
// reader needs before it trusts the checkpoint block that follows them.
func parseWALIndexHeader(raw []byte) (walIndexHeader, error) {
	var h walIndexHeader
	if len(raw) < walIndexHeaderSize {
		return h, fmt.Errorf("wal-index: %d bytes, shorter than the %d-byte header",
			len(raw), walIndexHeaderSize)
	}
	// The library writes two copies of the header and treats a disagreement as a dirty read.
	for i := 0; i < 48; i++ {
		if raw[i] != raw[48+i] {
			return h, fmt.Errorf("wal-index: the two header copies differ at byte %d", i)
		}
	}
	h.Version = binary.NativeEndian.Uint32(raw[0:4])
	if h.Version != walIndexVersion {
		return h, fmt.Errorf("wal-index: version %d, want %d", h.Version, walIndexVersion)
	}
	h.Change = binary.NativeEndian.Uint32(raw[8:12])
	h.IsInit = raw[12] != 0
	h.BigEndCksum = raw[13] != 0
	h.PageSize = uint32(binary.NativeEndian.Uint16(raw[14:16]))
	if h.PageSize == 1 {
		h.PageSize = 65536
	}
	if h.PageSize < 512 || h.PageSize > 65536 || h.PageSize&(h.PageSize-1) != 0 {
		return h, fmt.Errorf("wal-index: page size %d is not a power of two in 512..65536", h.PageSize)
	}
	h.MXFrame = binary.NativeEndian.Uint32(raw[16:20])
	h.NPage = binary.NativeEndian.Uint32(raw[20:24])
	h.FrameCksum[0] = binary.NativeEndian.Uint32(raw[24:28])
	h.FrameCksum[1] = binary.NativeEndian.Uint32(raw[28:32])
	h.Salt[0] = binary.NativeEndian.Uint32(raw[32:36])
	h.Salt[1] = binary.NativeEndian.Uint32(raw[36:40])
	h.Cksum[0] = binary.NativeEndian.Uint32(raw[40:44])
	h.Cksum[1] = binary.NativeEndian.Uint32(raw[44:48])
	s1, s2 := walIndexChecksum(raw[:40])
	if s1 != h.Cksum[0] || s2 != h.Cksum[1] {
		return h, fmt.Errorf("wal-index: header checksum %08x%08x, want %08x%08x",
			s1, s2, h.Cksum[0], h.Cksum[1])
	}
	if !h.IsInit {
		return h, fmt.Errorf("wal-index: the header is not initialised")
	}
	return h, nil
}

// parseWALIndex validates the header of a -shm region and returns it with the frame-to-page map
// the hash blocks describe. It errors on a short region, a header that is not a wal-index, two
// copies that disagree, a checksum mismatch, or a header with no frames.
func parseWALIndex(raw []byte) (walIndexHeader, map[uint32]uint32, error) {
	h, err := parseWALIndexHeader(raw)
	if err != nil {
		return h, nil, err
	}
	if h.MXFrame == 0 {
		return h, nil, fmt.Errorf("wal-index: no frames in the log")
	}
	pages := make(map[uint32]uint32)
	// walFramePage: which 32 KB hash block holds a frame.
	lastBlock := (h.MXFrame + walHashPageFrames - walFirstPageFrames - 1) / walHashPageFrames
	for block := uint32(0); block <= lastBlock; block++ {
		base := uint64(block) * walIndexPageSize
		if base+walIndexPageSize > uint64(len(raw)) {
			return h, nil, fmt.Errorf("wal-index: hash block %d is past the end of the region", block)
		}
		iZero := uint32(0)
		pgnoOff := base
		if block == 0 {
			pgnoOff = base + walIndexHeaderSize
		} else {
			iZero = walFirstPageFrames + (block-1)*walHashPageFrames
		}
		for slot := 0; slot < walHashSlots; slot++ {
			n := binary.NativeEndian.Uint16(raw[base+walHashTableOffset+uint64(slot)*2:])
			if n == 0 {
				continue
			}
			frame := iZero + uint32(n)
			if frame > h.MXFrame {
				return h, nil, fmt.Errorf("wal-index: hash slot %d in block %d names frame %d past mxFrame %d",
					slot, block, frame, h.MXFrame)
			}
			// aPgno is indexed by frame minus one.
			off := pgnoOff + uint64(n-1)*4
			pgno := binary.NativeEndian.Uint32(raw[off : off+4])
			if pgno == 0 {
				return h, nil, fmt.Errorf("wal-index: frame %d names page 0", frame)
			}
			pages[frame] = pgno
		}
	}
	if len(pages) == 0 {
		return h, nil, fmt.Errorf("wal-index: the hash table has no entries")
	}
	return h, pages, nil
}
