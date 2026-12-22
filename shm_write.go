package sqlite

import (
	"encoding/binary"
	"fmt"
)

// Building a wal-index region from a header and a frame-to-page map.
//
// This is the counterpart of parseWALIndex. It is not used for writing a database yet; the tests
// compare a region built here with the region the C library published for the same WAL, so a
// writer can be trusted before it is wired into the pager.

// walHash is the C library's page hash: (P*383) modulo the 8192 slots.
func walHash(pgno uint32) int {
	return int((pgno * 383) & (walHashSlots - 1))
}

// walHashBlock is the 32 KB index page that holds a frame's hash entry.
func walHashBlock(frame uint32) uint32 {
	return (frame + walHashPageFrames - walFirstPageFrames - 1) / walHashPageFrames
}

// buildWALIndex serialises a header and a frame map the way the C library lays out the region.
// frames maps a frame number to the database page it holds; every frame from 1 to h.MXFrame must
// be present. The region is at least one 32 KB page, and larger when the frames need more hash
// blocks. The caller supplies a header; aCksum is recomputed.
func buildWALIndex(h walIndexHeader, frames map[uint32]uint32) ([]byte, error) {
	if h.MXFrame == 0 {
		return nil, fmt.Errorf("wal-index: no frames")
	}
	blocks := walHashBlock(h.MXFrame) + 1
	raw := make([]byte, int(blocks)*walIndexPageSize)
	put32 := func(off int, v uint32) { binary.NativeEndian.PutUint32(raw[off:off+4], v) }
	writeWALIndexHeader(raw, h)
	// The checkpoint block after the two headers. A freshly recovered region has no backfill,
	// slot 0 zero, slot 1 at the end of the log and the rest unused, which is what the C library
	// writes when it recovers a WAL.
	put32(96, 0)
	put32(100, 0)
	put32(104, h.MXFrame)
	for i := 2; i < 8; i++ {
		put32(100+4*i, 0xffffffff)
	}
	for i := 0; i < 8; i++ {
		raw[120+i] = 0
	}
	put32(128, h.MXFrame)
	put32(132, 0)
	// The page map and the hash. Frames are inserted in order; a collision probes linearly.
	for frame := uint32(1); frame <= h.MXFrame; frame++ {
		pgno, ok := frames[frame]
		if !ok || pgno == 0 {
			return nil, fmt.Errorf("wal-index: frame %d has no page", frame)
		}
		block := walHashBlock(frame)
		base := int(block) * walIndexPageSize
		iZero := uint32(0)
		pgnoBase := base
		if block == 0 {
			pgnoBase = base + walIndexHeaderSize
		} else {
			iZero = walFirstPageFrames + (block-1)*walHashPageFrames
		}
		slotInBlock := frame - iZero
		binary.NativeEndian.PutUint32(raw[pgnoBase+int(slotInBlock-1)*4:], pgno)
		key := walHash(pgno)
		for {
			off := base + walHashTableOffset + key*2
			if binary.NativeEndian.Uint16(raw[off:off+2]) == 0 {
				binary.NativeEndian.PutUint16(raw[off:off+2], uint16(slotInBlock))
				break
			}
			key = (key + 1) & (walHashSlots - 1)
		}
	}
	return raw, nil
}

// walIndexForWAL builds the wal-index header and frame map a WAL file describes, so a -shm can be
// written for a log this engine produced. The WAL header and frame headers are big-endian; the
// salt and frame checksum are copied as bytes, because the wal-index stores them in host order.
func walIndexForWAL(wal []byte, pageSize int) (walIndexHeader, map[uint32]uint32, error) {
	var h walIndexHeader
	if len(wal) < 32 {
		return h, nil, fmt.Errorf("wal-index: a %d-byte log is shorter than its header", len(wal))
	}
	be := binary.BigEndian
	magic := be.Uint32(wal[0:4])
	if magic != 0x377f0682 && magic != 0x377f0683 {
		return h, nil, fmt.Errorf("wal-index: bad WAL magic %08x", magic)
	}
	walPageSize := int(be.Uint32(wal[8:12]))
	if walPageSize == 1 {
		walPageSize = 65536
	}
	if pageSize == 0 {
		pageSize = walPageSize
	}
	if walPageSize != pageSize || pageSize < 512 || pageSize > 65536 || pageSize&(pageSize-1) != 0 {
		return h, nil, fmt.Errorf("wal-index: WAL page size %d does not match %d", walPageSize, pageSize)
	}
	frameSize := 24 + pageSize
	nFrames := (len(wal) - 32) / frameSize
	if nFrames == 0 {
		return h, nil, fmt.Errorf("wal-index: the log holds no frames")
	}
	frames := make(map[uint32]uint32, nFrames)
	mxFrame := uint32(0)
	nPage := uint32(0)
	var frameCksum [2]uint32
	for i := 0; i < nFrames; i++ {
		off := 32 + i*frameSize
		pgno := be.Uint32(wal[off : off+4])
		if pgno == 0 {
			return h, nil, fmt.Errorf("wal-index: frame %d names page 0", i+1)
		}
		if be.Uint32(wal[off+8:off+12]) != be.Uint32(wal[16:20]) ||
			be.Uint32(wal[off+12:off+16]) != be.Uint32(wal[20:24]) {
			return h, nil, fmt.Errorf("wal-index: frame %d has a different salt", i+1)
		}
		frames[uint32(i+1)] = pgno
		if dbSize := be.Uint32(wal[off+4 : off+8]); dbSize != 0 {
			mxFrame = uint32(i + 1)
			nPage = dbSize
			// The frame header stores the running checksum big-endian; the wal-index
			// stores the same numbers in host order.
			frameCksum[0] = be.Uint32(wal[off+16 : off+20])
			frameCksum[1] = be.Uint32(wal[off+20 : off+24])
		}
	}
	if mxFrame == 0 {
		return h, nil, fmt.Errorf("wal-index: the log has no committed frame")
	}
	// Frames after the last commit are not part of the snapshot.
	for f := mxFrame + 1; f <= uint32(nFrames); f++ {
		delete(frames, f)
	}
	h = walIndexHeader{
		Version:     walIndexVersion,
		IsInit:      true,
		BigEndCksum: magic&1 != 0,
		PageSize:    uint32(pageSize),
		MXFrame:     mxFrame,
		NPage:       nPage,
		FrameCksum:  frameCksum,
		Salt: [2]uint32{
			binary.NativeEndian.Uint32(wal[16:20]),
			binary.NativeEndian.Uint32(wal[20:24]),
		},
	}
	return h, frames, nil
}

// writeWALIndexHeader writes both header copies and their checksum at the start of raw.
func writeWALIndexHeader(raw []byte, h walIndexHeader) {
	put32 := func(off int, v uint32) { binary.NativeEndian.PutUint32(raw[off:off+4], v) }
	put16 := func(off int, v uint16) { binary.NativeEndian.PutUint16(raw[off:off+2], v) }
	write := func(off int) {
		put32(off+0, h.Version)
		put32(off+4, 0)
		put32(off+8, h.Change)
		if h.IsInit {
			raw[off+12] = 1
		} else {
			raw[off+12] = 0
		}
		if h.BigEndCksum {
			raw[off+13] = 1
		} else {
			raw[off+13] = 0
		}
		szPage := h.PageSize
		if szPage == 65536 {
			szPage = 1
		}
		put16(off+14, uint16(szPage))
		put32(off+16, h.MXFrame)
		put32(off+20, h.NPage)
		put32(off+24, h.FrameCksum[0])
		put32(off+28, h.FrameCksum[1])
		put32(off+32, h.Salt[0])
		put32(off+36, h.Salt[1])
		put32(off+40, 0)
		put32(off+44, 0)
	}
	write(0)
	s1, s2 := walIndexChecksum(raw[:40])
	put32(40, s1)
	put32(44, s2)
	copy(raw[48:96], raw[0:48])
}

// updateWALIndex adds the frames a WAL has appended to an existing region, leaving the checkpoint
// block and the read marks alone. A reader that pinned an earlier mxFrame therefore keeps its
// snapshot, while a new reader sees the frames added here.
//
// This is the in-memory step. Writing it to a -shm another process has mapped needs the header
// update to be atomic with respect to that process, which is the caller's responsibility.
func updateWALIndex(region, wal []byte, pageSize int) ([]byte, error) {
	old, oldFrames, err := parseWALIndex(region)
	if err != nil {
		return nil, err
	}
	h, frames, err := walIndexForWAL(wal, pageSize)
	if err != nil {
		return nil, err
	}
	if h.Salt != old.Salt || h.MXFrame < old.MXFrame {
		// The log was reset or replaced: start a fresh region and let readers recover.
		return buildWALIndex(h, frames)
	}
	if h.MXFrame == old.MXFrame {
		return region, nil
	}
	blocks := walHashBlock(h.MXFrame) + 1
	if len(region) < int(blocks)*walIndexPageSize {
		grown := make([]byte, int(blocks)*walIndexPageSize)
		copy(grown, region)
		region = grown
	}
	// The header change counter advances with the log.
	h.Change = old.Change + 1
	writeWALIndexHeader(region, h)
	for frame := old.MXFrame + 1; frame <= h.MXFrame; frame++ {
		pgno, ok := frames[frame]
		if !ok || pgno == 0 {
			return nil, fmt.Errorf("wal-index: frame %d has no page", frame)
		}
		block := walHashBlock(frame)
		base := int(block) * walIndexPageSize
		iZero := uint32(0)
		pgnoBase := base
		if block == 0 {
			pgnoBase = base + walIndexHeaderSize
		} else {
			iZero = walFirstPageFrames + (block-1)*walHashPageFrames
		}
		slotInBlock := frame - iZero
		binary.NativeEndian.PutUint32(region[pgnoBase+int(slotInBlock-1)*4:], pgno)
		key := walHash(pgno)
		for {
			off := base + walHashTableOffset + key*2
			if binary.NativeEndian.Uint16(region[off:off+2]) == 0 {
				binary.NativeEndian.PutUint16(region[off:off+2], uint16(slotInBlock))
				break
			}
			key = (key + 1) & (walHashSlots - 1)
		}
	}
	_ = oldFrames
	return region, nil
}
