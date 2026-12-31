package sqlite

import (
	"os"
	"path/filepath"
	"sync"
)

type pathLock struct {
	mu       sync.RWMutex
	refs     int
	fileMu   sync.Mutex
	fileRead int
	// writers counts the writable handles open on this path. A statement on the
	// only writable handle does not have to check whether another connection
	// committed: the read lock keeps other processes out, and this counter keeps
	// the connections of this process in view.
	writers int
	// writerGen counts writable opens, so a handle can tell whether another
	// connection has appeared (and possibly committed) since it last refreshed.
	writerGen int
	// snapshots counts the live reader snapshots taken on this path. A commit does
	// not overwrite the main file, so a snapshot stays valid until a checkpoint or a
	// VACUUM rewrites it, and those refuse to run while a snapshot exists.
	snapMu    sync.Mutex
	snapshots int
	// shmMu guards the wal-index descriptor and the read marks this process holds on the
	// path. One descriptor serves every handle: POSIX record locks belong to the process, so
	// closing one descriptor would drop locks taken through another.
	shmMu         sync.Mutex
	shmFile       *os.File
	shmRefs       int
	shmMarks      int
	shmSlots      map[int]int
	shmCheckpoint bool
	// held records which byte ranges of the database file this process has locked, and
	// pending the descriptors of closed handles whose close waits for those locks to go.
	// POSIX record locks belong to the process: closing any descriptor on the file drops
	// every lock the process holds on it, including one taken through another handle.
	// heldMu guards both.
	heldMu  sync.Mutex
	held    map[[2]int64]bool
	pending []*os.File
}

// fileOwners maps each open database descriptor to the path lock of its path, so that
// recording a lock takes no path lookup and no global mutex.
var fileOwners sync.Map

// ownFile registers f as a database descriptor of p.
func (p *pathLock) ownFile(f *os.File) {
	if p != nil && f != nil {
		fileOwners.Store(f, p)
	}
}

// addSnapshot registers a reader snapshot and returns the function that releases
// it.
func (p *pathLock) addSnapshot() func() {
	if p == nil {
		return func() {}
	}
	p.snapMu.Lock()
	p.snapshots++
	p.snapMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.snapMu.Lock()
			p.snapshots--
			p.snapMu.Unlock()
		})
	}
}

// soleWriter reports whether this is the only writable handle on the path, along
// with the generation a caller must match to trust that nothing else opened it.
// It returns false whenever a writable handle has been opened or closed since that
// generation, so a handle that saw a second connection always refreshes.
func (p *pathLock) soleWriter(gen int) bool {
	if p == nil {
		return true
	}
	pathLocksMu.Lock()
	ok := p.writers <= 1 && p.writerGen == gen
	pathLocksMu.Unlock()
	return ok
}

// writerGeneration returns the current writable-open generation.
func (p *pathLock) writerGeneration() int {
	if p == nil {
		return 0
	}
	pathLocksMu.Lock()
	n := p.writerGen
	pathLocksMu.Unlock()
	return n
}

// hasSnapshots reports whether a reader snapshot is live on this path.
func (p *pathLock) hasSnapshots() bool {
	if p == nil {
		return false
	}
	p.snapMu.Lock()
	defer p.snapMu.Unlock()
	return p.snapshots > 0
}

// acquireSHMFileLocked opens the path's wal-index descriptor if needed. The caller holds shmMu.
func (p *pathLock) acquireSHMFileLocked(path string, create bool) (*os.File, error) {
	if p.shmFile == nil {
		f, err := openSHMFile(path+"-shm", create)
		if err != nil {
			return nil, err
		}
		p.shmFile = f
	}
	p.shmRefs++
	return p.shmFile, nil
}

// acquireSHMFile takes a reference to the path's shared wal-index descriptor. Every lock on the
// region must go through this one descriptor: POSIX record locks belong to the process, so closing
// a second descriptor for the same file would drop locks taken through the first.
func (p *pathLock) acquireSHMFile(path string, create bool) (*os.File, error) {
	if p == nil {
		return nil, ErrLocked
	}
	p.shmMu.Lock()
	defer p.shmMu.Unlock()
	if p.shmCheckpoint {
		return nil, ErrLocked
	}
	return p.acquireSHMFileLocked(path, create)
}

// acquireSHMFileForCheckpoint takes a reference for a checkpoint, which already holds the
// path's write lock and has stopped new readers. The caller holds no shmMu.
func (p *pathLock) acquireSHMFileForCheckpoint(path string, create bool) (*os.File, error) {
	if p == nil {
		return nil, ErrLocked
	}
	p.shmMu.Lock()
	defer p.shmMu.Unlock()
	return p.acquireSHMFileLocked(path, create)
}

// releaseSHMFileForCheckpoint drops the checkpoint's reference.
func (p *pathLock) releaseSHMFileForCheckpoint() {
	if p == nil {
		return
	}
	p.shmMu.Lock()
	p.releaseSHMFileLocked()
	p.shmMu.Unlock()
}

// releaseSHMFile drops a reference taken by acquireSHMFile.
func (p *pathLock) releaseSHMFile() {
	if p == nil {
		return
	}
	p.shmMu.Lock()
	defer p.shmMu.Unlock()
	if p.shmMarks > 0 {
		p.shmRefs--
	}
	if p.shmRefs == 0 && p.shmMarks == 0 && p.shmFile != nil {
		_ = p.shmFile.Close()
		p.shmFile = nil
		p.shmSlots = nil
	}
}

// acquireSHMRead takes a read mark for frame on the path's shared wal-index descriptor. It returns
// ErrLocked when no mark can be taken, in which case the caller uses the file lock instead.
func (p *pathLock) acquireSHMRead(path string, frame uint32) (*shmReadMark, error) {
	if p == nil || frame == 0 {
		return nil, ErrLocked
	}
	p.shmMu.Lock()
	defer p.shmMu.Unlock()
	if p.shmCheckpoint {
		return nil, ErrLocked
	}
	if _, err := p.acquireSHMFileLocked(path, false); err != nil {
		return nil, err
	}
	if p.shmSlots == nil {
		p.shmSlots = map[int]int{}
	}
	mark, err := claimSHMReadMark(p.shmFile, frame, func(slot int) bool { return p.shmSlots[slot] > 0 })
	if err != nil {
		p.releaseSHMFileLocked()
		return nil, err
	}
	p.shmSlots[3+mark.slot]++
	p.shmMarks++
	return mark, nil
}

// releaseSHMFileLocked drops a file reference; the caller holds shmMu.
func (p *pathLock) releaseSHMFileLocked() {
	if p.shmMarks > 0 {
		p.shmRefs--
	}
	if p.shmRefs == 0 && p.shmMarks == 0 && p.shmFile != nil {
		_ = p.shmFile.Close()
		p.shmFile = nil
		p.shmSlots = nil
	}
}

// releaseSHMRead drops a read mark taken by acquireSHMRead. The shared lock is released when the
// last lease on that mark goes away, and the descriptor closes when the last lease does.
func (p *pathLock) releaseSHMRead(mark *shmReadMark) {
	if p == nil || mark == nil {
		return
	}
	p.shmMu.Lock()
	defer p.shmMu.Unlock()
	slot := 3 + mark.slot
	if p.shmSlots[slot] > 0 {
		p.shmSlots[slot]--
		if p.shmSlots[slot] == 0 && p.shmFile != nil {
			_ = unlockSHMByte(p.shmFile, slot)
		}
	}
	if p.shmMarks > 0 {
		p.shmMarks--
	}
	p.releaseSHMFileLocked()
	mark.f = nil
}

// hasSHMReaders reports whether this process holds a read mark on the path.
func (p *pathLock) hasSHMReaders() bool {
	if p == nil {
		return false
	}
	p.shmMu.Lock()
	defer p.shmMu.Unlock()
	return p.shmMarks > 0
}

// beginSHMCheckpoint stops new read marks while a checkpoint runs.
func (p *pathLock) beginSHMCheckpoint() error {
	if p == nil {
		return nil
	}
	p.shmMu.Lock()
	defer p.shmMu.Unlock()
	if p.shmMarks > 0 {
		return ErrLocked
	}
	p.shmCheckpoint = true
	return nil
}

func (p *pathLock) endSHMCheckpoint() {
	if p == nil {
		return
	}
	p.shmMu.Lock()
	p.shmCheckpoint = false
	p.shmMu.Unlock()
}

var (
	pathLocksMu sync.Mutex
	pathLocks   = map[string]*pathLock{}
)

func acquirePath(path string) (*pathLock, string) {
	key, err := filepath.Abs(path)
	if err != nil {
		key = path
	}
	pathLocksMu.Lock()
	defer pathLocksMu.Unlock()
	p := pathLocks[key]
	if p == nil {
		p = &pathLock{}
		pathLocks[key] = p
	}
	p.refs++
	return p, key
}

// noteFileLock records that f's file has the byte range [start, start+length) locked
// (held) or unlocked by this process, and returns whether the range was held before.
// Length 0 is "to the end of the file", so unlocking it clears every range. A caller
// notes a lock before it takes it, so a close never sees the lock as absent.
func noteFileLock(f *os.File, start, length int64, held bool) (was bool) {
	v, ok := fileOwners.Load(f)
	if !ok {
		return false
	}
	p := v.(*pathLock)
	p.heldMu.Lock()
	was = p.held[[2]int64{start, length}]
	switch {
	case held:
		if p.held == nil {
			p.held = map[[2]int64]bool{}
		}
		p.held[[2]int64{start, length}] = true
	case start == 0 && length == 0:
		clear(p.held)
	default:
		delete(p.held, [2]int64{start, length})
	}
	var closing []*os.File
	if len(p.held) == 0 {
		closing, p.pending = p.pending, nil
	}
	p.heldMu.Unlock()
	for _, c := range closing {
		_ = c.Close()
	}
	return was
}

// forgetFileLock drops the record of one byte range, for a lock whose syscall failed.
func forgetFileLock(f *os.File, start, length int64) {
	v, ok := fileOwners.Load(f)
	if !ok {
		return
	}
	p := v.(*pathLock)
	p.heldMu.Lock()
	delete(p.held, [2]int64{start, length})
	var closing []*os.File
	if len(p.held) == 0 {
		closing, p.pending = p.pending, nil
	}
	p.heldMu.Unlock()
	for _, c := range closing {
		_ = c.Close()
	}
}

// closeFile closes a handle's database descriptor. While another handle on the path holds
// a lock, closing would drop that lock, so the close waits until no lock is held or the
// last handle on the path is gone.
func (p *pathLock) closeFile(f *os.File) error {
	fileOwners.Delete(f)
	pathLocksMu.Lock()
	last := p.refs <= 1
	pathLocksMu.Unlock()
	if last {
		return f.Close()
	}
	p.heldMu.Lock()
	defer p.heldMu.Unlock()
	if len(p.held) > 0 {
		p.pending = append(p.pending, f)
		return nil
	}
	return f.Close()
}

func releasePath(p *pathLock, key string) {
	if p == nil {
		return
	}
	pathLocksMu.Lock()
	defer pathLocksMu.Unlock()
	p.refs--
	if p.refs <= 0 {
		p.heldMu.Lock()
		for _, c := range p.pending {
			_ = c.Close()
		}
		p.pending = nil
		p.heldMu.Unlock()
		delete(pathLocks, key)
		// The wal-index descriptor stays open for as long as any handle on the path
		// does, which keeps the deadman-switch byte held shared the way a C connection
		// does, so a later opener does not truncate a live region. The last handle
		// closes it.
		p.shmMu.Lock()
		if p.shmFile != nil {
			_ = p.shmFile.Close()
			p.shmFile = nil
			p.shmSlots = nil
		}
		p.shmMu.Unlock()
	}
}

func (p *pathLock) acquireFileRead(f *os.File) error {
	p.fileMu.Lock()
	defer p.fileMu.Unlock()
	if p.fileRead == 0 {
		if err := lockFile(f, false); err != nil {
			return err
		}
	}
	p.fileRead++
	return nil
}

func (p *pathLock) releaseFileRead(f *os.File) {
	p.fileMu.Lock()
	defer p.fileMu.Unlock()
	if p.fileRead <= 0 {
		return
	}
	p.fileRead--
	if p.fileRead == 0 {
		_ = unlockFile(f)
	}
}
