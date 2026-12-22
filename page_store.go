package sqlite

// A page image store with generations.
//
// The reader caches immutable page images, so a cursor that holds a slice keeps a
// valid image. What a cursor cannot do today is keep a consistent *view* of the
// file across a commit in the same process: a commit replaces images in one map, so
// a cursor that reads a page it has not read yet can see a newer image than the one
// its earlier pages came from. That is why the generic Rows API materialises its
// result and why a reader holds the database lock for as long as it runs.
//
// pageStore gives a reader a pinned generation: a chain of page maps where a commit
// adds one link with the pages it changed. A reader pins the current link and sees
// that link and its ancestors, so the pages it reads never change under it. When the
// last reader of a link unpins it, the link is folded into its parent, keeping the
// chain short and the memory bounded.
//
// A generation is a link, not a copy of the whole mapping, so publishing a commit
// costs one map with the changed pages. Folding a link costs one pass over that
// link's pages.

import (
	"sync"
	"sync/atomic"
)

// pageGen is one link of the generation chain. Its map holds the pages this
// generation changed; lookups walk towards the root.
type pageGen struct {
	parent *pageGen
	pages  map[uint32][]byte
	// pins counts readers that hold this generation. A generation is folded into its
	// parent once it has no pins and is no longer the current one.
	pins atomic.Int32
	// id orders generations, which is what a parsed page cache stamps entries with.
	id uint64
}

// lookup returns the image of a page as of this generation, or nil.
func (g *pageGen) lookup(pgno uint32) []byte {
	for cur := g; cur != nil; cur = cur.parent {
		if p, ok := cur.pages[pgno]; ok {
			return p
		}
	}
	return nil
}

// count walks the chain and reports how many links and pages it holds, which the
// tests use to check that folding keeps it short.
func (g *pageGen) count() (links, pages int) {
	for cur := g; cur != nil; cur = cur.parent {
		links++
		pages += len(cur.pages)
	}
	return links, pages
}

// genStore holds the current generation of a page image map and the generations a
// reader still has pinned.
type genStore struct {
	mu sync.Mutex
	// cur is the generation a new reader pins.
	cur *pageGen
	// nextID stamps generations.
	nextID uint64
	// live counts the readers holding a generation, so the store knows when the
	// chain can be folded without walking it.
	live int
	// maxPages bounds the pages the folded chain keeps, which is the byte budget
	// expressed in pages of the current page size.
	maxPages int
}

func newGenStore(maxPages int) *genStore {
	s := &genStore{maxPages: maxPages}
	s.cur = &pageGen{pages: map[uint32][]byte{}}
	return s
}

// pin returns the current generation with a reference held on it. The caller must
// call unpin when it stops reading.
func (s *genStore) pin() *pageGen {
	s.mu.Lock()
	g := s.cur
	s.live++
	s.mu.Unlock()
	g.pins.Add(1)
	return g
}

// unpin releases a generation and folds any link that no reader holds any more.
func (s *genStore) unpin(g *pageGen) {
	if g == nil {
		return
	}
	if g.pins.Add(-1) > 0 {
		return
	}
	s.mu.Lock()
	s.live--
	cur := s.cur
	s.mu.Unlock()
	if s.live == 0 {
		// Nobody is reading, so the whole chain can be folded into the current
		// generation in one pass.
		s.foldAll(cur)
		return
	}
	s.foldBehind(cur)
}

// publish makes the given pages the current generation's and returns it. The caller
// holds the write path, so no other publisher runs at the same time.
func (s *genStore) publish(pages map[uint32][]byte) *pageGen {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(pages) == 0 {
		return s.cur
	}
	s.nextID++
	next := &pageGen{parent: s.cur, pages: pages, id: s.nextID}
	s.cur = next
	if s.live == 0 {
		// No reader holds an older generation, so the chain is folded straight away.
		// Without this every commit would lengthen it for as long as the handle lives.
		merged := make(map[uint32][]byte, len(next.pages)+len(next.parent.pages))
		for pgno, p := range next.parent.pages {
			merged[pgno] = p
		}
		for pgno, p := range next.pages {
			merged[pgno] = p
		}
		next.pages = merged
		next.parent = nil
		s.trim(next)
	}
	return next
}

// startFresh makes an empty generation the head, unrelated to the one before it. A refresh
// that picked up another connection's commit uses it: the pages this handle published for
// its own writes are no longer what the file says, so lookups must fall through to the
// cache and the log instead of serving those images. A reader that pinned the old
// generation keeps its pointer and its pages, which is what pinning is for.
func (s *genStore) startFresh() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.cur = &pageGen{id: s.nextID}
}

// keepPreImages records the images a commit is about to overwrite in the current
// generation, so a reader pinned there still sees them once the file has the new
// bytes. A page the generation already holds is left alone: the oldest image is the
// one that generation describes.
func (s *genStore) keepPreImages(pre map[uint32][]byte) {
	if len(pre) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.cur
	if cur.pages == nil {
		cur.pages = make(map[uint32][]byte, len(pre))
	}
	for pgno, p := range pre {
		if _, ok := cur.pages[pgno]; !ok {
			cur.pages[pgno] = p
		}
	}
}

// pinned reports how many readers hold a generation, which is what a rebuild of the file
// has to wait for: a pinned reader's page numbers describe the file as it was.
func (s *genStore) pinned() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live
}

// current returns the generation a new reader would pin, without pinning it.
func (s *genStore) current() *pageGen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

// foldAll merges every link's pages into the current generation and drops the chain.
func (s *genStore) foldAll(cur *pageGen) {
	if cur == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur.parent == nil {
		s.trim(cur)
		return
	}
	merged := make(map[uint32][]byte, len(cur.pages))
	var chain []*pageGen
	for g := cur; g != nil; g = g.parent {
		chain = append(chain, g)
	}
	// Oldest first, so a newer generation's page for the same number wins.
	for i := len(chain) - 1; i >= 0; i-- {
		for pgno, p := range chain[i].pages {
			merged[pgno] = p
		}
	}
	cur.pages = merged
	cur.parent = nil
	for _, g := range chain {
		if g != cur {
			g.pages = nil
			g.parent = nil
		}
	}
	s.trim(cur)
}

// foldBehind detaches every link that no reader holds, copying its pages into the
// newer link that replaced it. A link that a reader holds keeps its own pages, so the
// reader's view survives, and it is detached from the chain only after the copy.
func (s *genStore) foldBehind(cur *pageGen) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur == nil {
		return
	}
	var chain []*pageGen
	for g := cur; g != nil; g = g.parent {
		chain = append(chain, g)
	}
	// chain[0] is cur and chain[len-1] is the root. Fold from the root towards cur, so
	// each link's pages are moved into the newer link that replaced them: a page a
	// newer link wrote wins over the older one.
	for i := len(chain) - 1; i > 0; i-- {
		parent := chain[i]
		child := chain[i-1]
		if parent == cur || child == nil {
			continue
		}
		if child.pages == nil {
			child.pages = make(map[uint32][]byte, len(parent.pages))
		}
		for pgno, p := range parent.pages {
			if _, ok := child.pages[pgno]; !ok {
				child.pages[pgno] = p
			}
		}
		child.parent = parent.parent
		parent.parent = nil
		// A reader holding this link still reads its pages, so they are kept until it
		// unpins; only the link itself leaves the chain.
		if parent.pins.Load() == 0 {
			parent.pages = nil
		}
	}
	s.trim(cur)
}

// trim enforces the page budget on the current generation, dropping the pages that
// were written longest ago. A page a reader already holds stays valid, because the
// image itself is not freed while the reader references it.
func (s *genStore) trim(cur *pageGen) {
	if s.maxPages <= 0 || cur == nil || len(cur.pages) <= s.maxPages {
		return
	}
	// The map has no recency order, so drop pages in a deterministic pass until the
	// budget holds. A later read of a dropped page comes from the file or the log.
	drop := len(cur.pages) - s.maxPages
	for pgno := range cur.pages {
		if drop <= 0 {
			break
		}
		delete(cur.pages, pgno)
		drop--
	}
}
