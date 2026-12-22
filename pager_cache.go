package sqlite

import (
	"container/list"
	"sync"
)

// pageCache is a byte-budgeted LRU of decoded page images. Pages are immutable
// for a reader and for a read-only store, so cursors can hold a cached slice
// without copying it. The writer copies pages out before mutating them.
type pageCache struct {
	mu       sync.Mutex
	maxBytes int
	bytes    int
	ll       *list.List
	m        map[uint32]*list.Element
}

type cacheEntry struct {
	pgno uint32
	page []byte
}

func newPageCache(maxBytes int) *pageCache {
	return &pageCache{maxBytes: maxBytes, ll: list.New(), m: make(map[uint32]*list.Element)}
}

func (c *pageCache) get(pgno uint32) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[pgno]
	if !ok {
		return nil, false
	}
	c.ll.MoveToFront(e)
	return e.Value.(*cacheEntry).page, true
}

func (c *pageCache) put(pgno uint32, page []byte) {
	if c == nil || len(page) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[pgno]; ok {
		ent := e.Value.(*cacheEntry)
		c.bytes += len(page) - len(ent.page)
		ent.page = page
		c.ll.MoveToFront(e)
	} else {
		e := c.ll.PushFront(&cacheEntry{pgno: pgno, page: page})
		c.m[pgno] = e
		c.bytes += len(page)
	}
	for c.bytes > c.maxBytes && c.ll.Len() > 1 {
		e := c.ll.Back()
		if e == nil {
			break
		}
		ent := e.Value.(*cacheEntry)
		delete(c.m, ent.pgno)
		c.bytes -= len(ent.page)
		c.ll.Remove(e)
	}
}

// copyInto shares up to maxPages of this cache's page images with dst. The images
// are immutable, so both caches hold the same slice. A reader snapshot uses it to
// start with the pages its parent already has.
func (c *pageCache) copyInto(dst *pageCache, maxPages int) int {
	if c == nil || dst == nil || maxPages <= 0 {
		return 0
	}
	type pair struct {
		pgno uint32
		page []byte
	}
	// The source is locked only long enough to collect the pages, so the two caches
	// are never locked at the same time in opposite orders.
	c.mu.Lock()
	pairs := make([]pair, 0, maxPages)
	for e := c.ll.Front(); e != nil && len(pairs) < maxPages; e = e.Next() {
		ent := e.Value.(*cacheEntry)
		pairs = append(pairs, pair{pgno: ent.pgno, page: ent.page})
	}
	c.mu.Unlock()
	for _, p := range pairs {
		dst.put(p.pgno, p.page)
	}
	return len(pairs)
}

func (c *pageCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.ll.Init()
	c.m = make(map[uint32]*list.Element)
	c.bytes = 0
	c.mu.Unlock()
}

// set stores page without copying; callers pass an immutable image.
func (c *pageCache) set(pgno uint32, page []byte) {
	c.put(pgno, page)
}

// dropAbove removes entries for pages past the file's page count.
func (c *pageCache) dropAbove(last uint32) {
	if c == nil {
		return
	}
	c.mu.Lock()
	for pgno, e := range c.m {
		if pgno > last {
			ent := e.Value.(*cacheEntry)
			c.bytes -= len(ent.page)
			c.ll.Remove(e)
			delete(c.m, pgno)
		}
	}
	c.mu.Unlock()
}

func (c *pageCache) setMaxBytes(n int) {
	if c == nil || n < 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maxBytes = n
	for c.bytes > c.maxBytes && c.ll.Len() > 1 {
		e := c.ll.Back()
		if e == nil {
			break
		}
		ent := e.Value.(*cacheEntry)
		delete(c.m, ent.pgno)
		c.bytes -= len(ent.page)
		c.ll.Remove(e)
	}
}
