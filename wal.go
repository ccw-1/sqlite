package sqlite

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// A SQLite write-ahead log holds page images committed after the last
// checkpoint. The format (from the SQLite documentation and wal.c):
//
//	header  32 bytes, big endian: magic, version, page size, checkpoint
//	        sequence, salt1, salt2, checksum1, checksum2
//	frame   24 bytes + one page: page number, database size after the commit
//	        (0 when the frame does not commit), salt1, salt2, checksum1,
//	        checksum2, page bytes
//
// The checksum covers the WAL header and then the first eight bytes of every
// frame header plus its page, chaining through the file. The page number must
// be non-zero and the salt must match the header. A frame whose checksum fails
// ends the valid prefix, so a torn tail is ignored. A frame with a non-zero
// database size is a commit; the last commit is the state a reader sees.
const (
	walHeaderSize = 32
	walFrameHdr   = 24
	walMagic      = 0x377f0682
	walVersion    = 3007000
)

// walLog is the committed content of a write-ahead log: the latest page image
// of each page and the database size at the last commit.
type walIndex struct {
	size     int64
	mod      int64
	pageSize int
	salt     [8]byte
	big      bool
	pages    map[uint32]int64
	nPage    uint32
	end      int64
	s1, s2   uint32
}

var (
	walIndexMu sync.Mutex
	walIndexes = make(map[string]walIndex)
)

func walIndexKey(path string) string {
	if a, err := filepath.Abs(path); err == nil {
		return a
	}
	return path
}

func getWALIndex(path string, size, mod int64, pageSize int, salt [8]byte) (walIndex, bool) {
	walIndexMu.Lock()
	defer walIndexMu.Unlock()
	idx, ok := walIndexes[walIndexKey(path)]
	if !ok || idx.size != size || idx.mod != mod || idx.pageSize != pageSize || idx.salt != salt {
		return walIndex{}, false
	}
	return idx, true
}

func putWALIndex(path string, idx walIndex) {
	walIndexMu.Lock()
	defer walIndexMu.Unlock()
	if len(walIndexes) > 64 {
		walIndexes = make(map[string]walIndex)
	}
	walIndexes[walIndexKey(path)] = idx
}

type walLog struct {
	f      *os.File
	pages  map[uint32]int64 // page number -> offset of its bytes in the log
	nPage  uint32
	sz     int
	big    bool
	salt   [8]byte
	s1, s2 uint32
	end    int64
	header [walHeaderSize]byte
	// parsedFrames counts the frames this read had to parse; tests use it to
	// check that the sidecar made the read incremental.
	parsedFrames int
}

// walChecksum folds the bytes of a WAL header or frame into the running
// checksum pair. big reports big-endian 32-bit words; otherwise the words are
// little-endian. n must be a multiple of 8.
func walChecksum(big bool, a []byte, s1, s2 uint32) (uint32, uint32) {
	for i := 0; i+8 <= len(a); i += 8 {
		var w0, w1 uint32
		if big {
			w0 = binary.BigEndian.Uint32(a[i:])
			w1 = binary.BigEndian.Uint32(a[i+4:])
		} else {
			w0 = binary.LittleEndian.Uint32(a[i:])
			w1 = binary.LittleEndian.Uint32(a[i+4:])
		}
		s1 += w0 + s2
		s2 += w1 + s1
	}
	return s1, s2
}

// readWAL parses a SQLite write-ahead log next to path. A missing log returns
// (nil, false, nil). A log whose header is not a valid WAL is ignored (nil,
// true, nil), which is what SQLite's recovery does: the main file is then the
// last checkpoint. A log that parses but has no complete commit is also
// ignored.
func readWAL(path string, pageSize int) (*walLog, bool, error) {
	f, err := os.Open(path + "-wal")
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, false, err
	}
	if st.Size() == 0 {
		f.Close()
		return nil, false, nil
	}
	// An unusable header means the log carries nothing a reader can use.
	ignore := func() (*walLog, bool, error) {
		f.Close()
		return nil, true, nil
	}
	if st.Size() < walHeaderSize {
		return ignore()
	}
	hdr := make([]byte, walHeaderSize)
	if _, err := f.ReadAt(hdr, 0); err != nil {
		f.Close()
		return nil, false, err
	}
	magic := binary.BigEndian.Uint32(hdr[0:4])
	if magic&0xfffffffe != walMagic {
		return ignore()
	}
	if v := binary.BigEndian.Uint32(hdr[4:8]); v != walVersion {
		return ignore()
	}
	sz := int(binary.BigEndian.Uint32(hdr[8:12]))
	if sz < minPageSize || sz > maxPageSize || sz&(sz-1) != 0 {
		return ignore()
	}
	// A caller that does not know the page size yet (an empty main file whose
	// database lives in the log) takes it from the header.
	if pageSize != 0 && sz != pageSize {
		return ignore()
	}
	big := magic&1 == 1
	s1, s2 := walChecksum(big, hdr[:24], 0, 0)
	if s1 != binary.BigEndian.Uint32(hdr[24:28]) || s2 != binary.BigEndian.Uint32(hdr[28:32]) {
		return ignore()
	}
	var salt [8]byte
	copy(salt[:], hdr[16:24])
	if idx, ok := getWALIndex(path, st.Size(), st.ModTime().UnixNano(), sz, salt); ok {
		pages := make(map[uint32]int64, len(idx.pages))
		for k, v := range idx.pages {
			pages[k] = v
		}
		w := &walLog{f: f, pages: pages, sz: sz, big: big, nPage: idx.nPage, end: idx.end, s1: idx.s1, s2: idx.s2}
		copy(w.salt[:], salt[:])
		copy(w.header[:], hdr)
		return w, true, nil
	}
	w := &walLog{f: f, pages: make(map[uint32]int64), sz: sz, big: big}
	copy(w.salt[:], salt[:])
	copy(w.header[:], hdr)
	pending := make(map[uint32]int64)
	frame := make([]byte, walFrameHdr+sz)
	size := st.Size()
	startOff := int64(walHeaderSize)
	// commitEnd and commitS1/commitS2 describe the last complete commit, not the end of the last
	// valid frame. Frames after it belong to a transaction that never committed; the next writer
	// truncates them away, and the checksum chain must be saved at the commit boundary so an
	// incremental sidecar read starts from the right state.
	commitEnd := int64(walHeaderSize)
	commitS1, commitS2 := s1, s2
	if st, ok := readWALIndexFile(path, sz, salt, size); ok {
		for k, v := range st.pages {
			w.pages[k] = v
		}
		startOff = st.parsedEnd
		commitEnd = st.parsedEnd
		s1, s2 = st.s1, st.s2
		commitS1, commitS2 = s1, s2
		w.nPage = st.nPage
	}
	for off := startOff; off+int64(len(frame)) <= size; off += int64(len(frame)) {
		w.parsedFrames++
		if _, err := f.ReadAt(frame, off); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				// The log was cut short under this read: the valid prefix ends here.
				break
			}
			// An I/O error is not the end of the log. Treating it as one would drop
			// committed transactions without a word.
			f.Close()
			return nil, false, err
		}
		pgno := binary.BigEndian.Uint32(frame[0:4])
		nTruncate := binary.BigEndian.Uint32(frame[4:8])
		if pgno == 0 || string(frame[8:16]) != string(salt[:]) {
			break
		}
		// Keep the running checksum in locals until this frame validates. A corrupt or torn
		// frame must not advance the chain that the sidecar records for the last commit.
		ns1, ns2 := walChecksum(big, frame[0:8], s1, s2)
		ns1, ns2 = walChecksum(big, frame[walFrameHdr:], ns1, ns2)
		if ns1 != binary.BigEndian.Uint32(frame[16:20]) || ns2 != binary.BigEndian.Uint32(frame[20:24]) {
			break
		}
		s1, s2 = ns1, ns2
		pending[pgno] = off + walFrameHdr
		if nTruncate != 0 {
			for k, v := range pending {
				w.pages[k] = v
			}
			pending = make(map[uint32]int64)
			w.nPage = nTruncate
			commitEnd = off + int64(len(frame))
			commitS1, commitS2 = s1, s2
		}
	}
	if w.nPage == 0 {
		// No complete commit: the main file is the last checkpoint.
		f.Close()
		return nil, true, nil
	}
	w.end = commitEnd
	w.s1, w.s2 = commitS1, commitS2
	writeWALIndexFile(path, walIdxState{parsedEnd: commitEnd, s1: commitS1, s2: commitS2, nPage: w.nPage, pages: w.pages}, sz, salt)
	pages := make(map[uint32]int64, len(w.pages))
	for k, v := range w.pages {
		pages[k] = v
	}
	putWALIndex(path, walIndex{size: st.Size(), mod: st.ModTime().UnixNano(), pageSize: sz, salt: salt, big: big, pages: pages, nPage: w.nPage, end: w.end, s1: w.s1, s2: w.s2})
	return w, true, nil
}

// readPage copies one page image from the log.
func (w *walLog) readPage(pgno uint32, buf []byte) (bool, error) {
	off, ok := w.pages[pgno]
	if !ok {
		return false, nil
	}
	if _, err := w.f.ReadAt(buf, off); err != nil {
		return true, err
	}
	return true, nil
}

func (w *walLog) close() {
	if w != nil && w.f != nil {
		w.f.Close()
		w.f = nil
	}
}
