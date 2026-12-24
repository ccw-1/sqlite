package sqlite

import (
	"encoding/binary"
	"hash/crc32"
	"os"
)

// A cross-process WAL index sidecar.
//
// The write-ahead log is a pure append stream, but a new connection has to read
// every frame to rebuild the page map. This sidecar stores the page map and the
// checksum chain at a byte offset in the log, so a reader (in this or another
// process) only parses the frames appended since. SQLite itself does not know
// the file; it uses the name "<db>-wal.idx" and validates its own header,
// checksum, salts and size, and silently ignores anything that does not match.

const (
	walIdxMagic   = "ZGWALIX1"
	walIdxVersion = 2
	walIdxHdrSize = 8 + 4 + 4 + 8 + 8 + 4 + 4 + 4 + 4
)

type walIdxState struct {
	parsedEnd int64
	s1, s2    uint32
	nPage     uint32
	pages     map[uint32]int64
}

func walIdxPath(path string) string { return path + "-wal.idx" }

func walIdxEncode(st walIdxState, pageSize int, salt [8]byte) []byte {
	buf := make([]byte, walIdxHdrSize+12*len(st.pages)+4)
	copy(buf[0:8], walIdxMagic)
	binary.BigEndian.PutUint32(buf[8:12], walIdxVersion)
	binary.BigEndian.PutUint32(buf[12:16], uint32(pageSize))
	copy(buf[16:24], salt[:])
	binary.BigEndian.PutUint64(buf[24:32], uint64(st.parsedEnd))
	binary.BigEndian.PutUint32(buf[32:36], st.s1)
	binary.BigEndian.PutUint32(buf[36:40], st.s2)
	binary.BigEndian.PutUint32(buf[40:44], st.nPage)
	binary.BigEndian.PutUint32(buf[44:48], uint32(len(st.pages)))
	off := walIdxHdrSize
	for pgno, frame := range st.pages {
		binary.BigEndian.PutUint32(buf[off:], pgno)
		binary.BigEndian.PutUint64(buf[off+4:], uint64(frame))
		off += 12
	}
	if off+4 != len(buf) {
		return nil
	}
	crc := crc32.ChecksumIEEE(buf[:off])
	binary.BigEndian.PutUint32(buf[off:], crc)
	return buf
}

// readWALIndexFile loads the sidecar when it still describes this log.
func readWALIndexFile(path string, pageSize int, salt [8]byte, size int64) (walIdxState, bool) {
	var st walIdxState
	raw, err := os.ReadFile(walIdxPath(path))
	if err != nil || len(raw) < walIdxHdrSize+4 {
		return st, false
	}
	if string(raw[0:8]) != walIdxMagic {
		return st, false
	}
	if binary.BigEndian.Uint32(raw[8:12]) != walIdxVersion {
		return st, false
	}
	if int(binary.BigEndian.Uint32(raw[12:16])) != pageSize {
		return st, false
	}
	if string(raw[16:24]) != string(salt[:]) {
		return st, false
	}
	st.parsedEnd = int64(binary.BigEndian.Uint64(raw[24:32]))
	if st.parsedEnd < walHeaderSize || st.parsedEnd > size {
		return st, false
	}
	if (st.parsedEnd-walHeaderSize)%int64(walFrameHdr+pageSize) != 0 {
		return st, false
	}
	st.s1 = binary.BigEndian.Uint32(raw[32:36])
	st.s2 = binary.BigEndian.Uint32(raw[36:40])
	st.nPage = binary.BigEndian.Uint32(raw[40:44])
	n := int(binary.BigEndian.Uint32(raw[44:48]))
	if n < 0 || walIdxHdrSize+12*n+4 != len(raw) {
		return st, false
	}
	if crc32.ChecksumIEEE(raw[:len(raw)-4]) != binary.BigEndian.Uint32(raw[len(raw)-4:]) {
		return st, false
	}
	st.pages = make(map[uint32]int64, n)
	off := walIdxHdrSize
	for i := 0; i < n; i++ {
		pgno := binary.BigEndian.Uint32(raw[off:])
		frame := int64(binary.BigEndian.Uint64(raw[off+4:]))
		if pgno == 0 || frame < walHeaderSize || frame >= size {
			return walIdxState{}, false
		}
		st.pages[pgno] = frame
		off += 12
	}
	return st, true
}

// writeWALIndexFile stores the sidecar atomically and ignores failures.
func writeWALIndexFile(path string, st walIdxState, pageSize int, salt [8]byte) {
	buf := walIdxEncode(st, pageSize, salt)
	if buf == nil {
		return
	}
	tmp := walIdxPath(path) + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	if _, err := f.Write(buf); err != nil {
		f.Close()
		os.Remove(tmp)
		return
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, walIdxPath(path)); err != nil {
		os.Remove(tmp)
	}
}

// removeWALIndexFile drops the sidecar, for example when the log is deleted.
func removeWALIndexFile(path string) {
	os.Remove(walIdxPath(path))
}
