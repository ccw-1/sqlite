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

func releasePath(p *pathLock, key string) {
	if p == nil {
		return
	}
	pathLocksMu.Lock()
	defer pathLocksMu.Unlock()
	p.refs--
	if p.refs <= 0 {
		delete(pathLocks, key)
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
