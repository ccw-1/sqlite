package sqlite

import (
	"math"
	"runtime/debug"
	"sync"
)

// The heap limit pragmas map to the Go runtime's memory limit, which belongs to the whole
// process. A connection's setting must not outlive the connection or override another
// one's, so the limits are kept per handle: the runtime limit is the lowest of them, and
// the limit the process had before the first one returns when the last one is gone.
var (
	heapMu     sync.Mutex
	heapLimits = map[*DB]int64{}
	heapBase   int64
)

// setHeapLimit records db's limit, where math.MaxInt64 means none, and applies the lowest.
func setHeapLimit(db *DB, limit int64) {
	heapMu.Lock()
	defer heapMu.Unlock()
	_, had := heapLimits[db]
	if limit == math.MaxInt64 {
		if !had {
			return
		}
		delete(heapLimits, db)
	} else {
		if len(heapLimits) == 0 {
			heapBase = debug.SetMemoryLimit(-1)
		}
		heapLimits[db] = limit
	}
	eff := heapBase
	for _, l := range heapLimits {
		if l < eff {
			eff = l
		}
	}
	debug.SetMemoryLimit(eff)
}
