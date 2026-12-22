package sqlite

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func pageBytes(n int, fill byte) []byte {
	return bytes.Repeat([]byte{fill}, n)
}

// TestPageGenPinnedReaderKeepsItsView requires a reader holding a generation to keep
// seeing the pages it pinned while a commit publishes new ones, which is what makes a
// lazy cursor possible: without it a reader that had not read a page yet would mix two
// states.
func TestPageGenPinnedReaderKeepsItsView(t *testing.T) {
	s := newGenStore(0)
	s.publish(map[uint32][]byte{1: pageBytes(8, 'a'), 2: pageBytes(8, 'a')})

	reader := s.pin()
	if got := reader.lookup(1); got == nil || got[0] != 'a' {
		t.Fatalf("pin saw %v", got)
	}
	s.publish(map[uint32][]byte{1: pageBytes(8, 'b'), 3: pageBytes(8, 'b')})

	if got := reader.lookup(1); got == nil || got[0] != 'a' {
		t.Fatalf("the pinned reader saw the new page 1: %v", got)
	}
	if got := reader.lookup(2); got == nil || got[0] != 'a' {
		t.Fatalf("the pinned reader lost page 2: %v", got)
	}
	if got := reader.lookup(3); got != nil {
		t.Fatalf("the pinned reader saw page 3, which its generation does not have")
	}
	// A new reader sees the new state.
	fresh := s.pin()
	if got := fresh.lookup(1); got == nil || got[0] != 'b' {
		t.Fatalf("a new reader saw %v", got)
	}
	if got := fresh.lookup(3); got == nil || got[0] != 'b' {
		t.Fatalf("a new reader did not see the new page 3")
	}
	s.unpin(fresh)
	s.unpin(reader)
}

// TestPageGenFoldsWhenReadersLeave requires the chain to be folded once the readers
// are gone, so a writer that commits repeatedly while no reader is active does not
// grow a chain.
func TestPageGenFoldsWhenReadersLeave(t *testing.T) {
	s := newGenStore(0)
	s.publish(map[uint32][]byte{1: pageBytes(4, 'a')})
	// A reader holds the first generation, so the publishes after it form a chain
	// instead of being folded away immediately.
	reader := s.pin()
	for i := 1; i < 20; i++ {
		s.publish(map[uint32][]byte{uint32(i + 1): pageBytes(4, byte('a'+i))})
	}
	if links, _ := s.current().count(); links < 2 {
		t.Fatalf("%d links with a reader pinned behind, expected a chain", links)
	}
	// The pinned reader still sees only its own page.
	if got := reader.lookup(20); got != nil {
		t.Fatalf("the pinned reader saw a later page: %v", got)
	}
	s.unpin(reader)
	if links, pages := s.current().count(); links != 1 || pages != 20 {
		t.Fatalf("after the last reader left: %d links, %d pages", links, pages)
	}
	// Every page is still readable through the folded generation, newest wins.
	if got := s.current().lookup(20); got == nil || got[0] != byte('a'+19) {
		t.Fatalf("page 20 after folding: %v", got)
	}
	if got := s.current().lookup(1); got == nil || got[0] != 'a' {
		t.Fatalf("page 1 after folding: %v", got)
	}
	// And a publish with no reader pinned folds straight away.
	s.publish(map[uint32][]byte{99: pageBytes(4, 'z')})
	if links, _ := s.current().count(); links != 1 {
		t.Fatalf("%d links after a publish with no reader", links)
	}
}

// TestPageGenFoldsBehindAPinnedReader requires the links behind a pinned reader to be
// folded into it, so a long-running reader does not keep a long chain alive.
func TestPageGenFoldsBehindAPinnedReader(t *testing.T) {
	s := newGenStore(0)
	s.publish(map[uint32][]byte{1: pageBytes(4, 'a')})
	reader := s.pin()
	for i := 0; i < 30; i++ {
		s.publish(map[uint32][]byte{uint32(100 + i): pageBytes(4, 'b')})
	}
	// Another reader pins and unpins the current generation, which folds the links
	// behind it that nobody holds.
	other := s.pin()
	s.unpin(other)
	if links, _ := s.current().count(); links > 2 {
		t.Fatalf("%d links with one reader pinned behind, expected at most 2", links)
	}
	if got := reader.lookup(1); got == nil || got[0] != 'a' {
		t.Fatalf("the pinned reader lost its page: %v", got)
	}
	if got := reader.lookup(100); got != nil {
		t.Fatalf("the pinned reader saw a page from after its generation")
	}
	s.unpin(reader)
	if links, _ := s.current().count(); links != 1 {
		t.Fatalf("%d links after every reader left", links)
	}
}

// TestPageGenBudget requires the folded generation to respect the page budget.
func TestPageGenBudget(t *testing.T) {
	s := newGenStore(10)
	for i := 0; i < 50; i++ {
		s.publish(map[uint32][]byte{uint32(i + 1): pageBytes(4, 'x')})
	}
	g := s.pin()
	s.unpin(g)
	if _, pages := s.current().count(); pages > 10 {
		t.Fatalf("%d pages held with a budget of 10", pages)
	}
}

// TestPageGenConcurrentReaders is the property the design exists for: several readers
// pinned at different generations each see a consistent state while writes continue.
func TestPageGenConcurrentReaders(t *testing.T) {
	s := newGenStore(0)
	s.publish(map[uint32][]byte{1: pageBytes(4, 1)})
	var gens []*pageGen
	for i := byte(2); i <= 6; i++ {
		gens = append(gens, s.pin())
		s.publish(map[uint32][]byte{1: pageBytes(4, i)})
	}
	for i, g := range gens {
		got := g.lookup(1)
		if got == nil || got[0] != byte(i+1) {
			t.Fatalf("reader %d saw %v, want %d", i, got, i+1)
		}
	}
	for _, g := range gens {
		s.unpin(g)
	}
	if links, _ := s.current().count(); links != 1 {
		t.Fatalf("%d links after all readers left", links)
	}
	if got := s.current().lookup(1); got == nil || got[0] != 6 {
		t.Fatalf("current page 1 = %v", got)
	}
}

// TestPageGenPublishEmptyIsNotAGeneration keeps a no-op publish from adding a link,
// which a commit that wrote nothing would otherwise do.
func TestPageGenPublishEmptyIsNotAGeneration(t *testing.T) {
	s := newGenStore(0)
	s.publish(map[uint32][]byte{1: pageBytes(4, 'a')})
	for i := 0; i < 5; i++ {
		s.publish(nil)
	}
	g := s.pin()
	s.unpin(g)
	if links, _ := s.current().count(); links != 1 {
		t.Fatalf("%d links after five empty publishes and a fold", links)
	}
	_ = fmt.Sprint()
}

// TestPageGenSnapshotAcrossCommit is the property the store exists for, end to end
// through the pager: a generation pinned before a commit keeps serving the page bytes
// the commit overwrote, and a generation pinned after it serves the new bytes. A page
// the commit did not touch is read from the file for both.
func TestPageGenSnapshotAcrossCommit(t *testing.T) {
	for _, mode := range []string{"delete", "wal"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "gen.db")
			db, err := Create(path, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("PRAGMA journal_mode=" + mode); err != nil {
				t.Fatal(err)
			}
			mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 40; i++ {
				if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?)", int64(i+1),
					fmt.Sprintf("value-%02d-%s", i, strings.Repeat("x", 60))); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			before := db.gens.pin()
			defer db.gens.unpin(before)
			// The row's page and the page the new text lands on.
			probe := uint32(2)
			oldPage, err := db.pageViewGen(probe, before)
			if err != nil {
				t.Fatal(err)
			}
			oldCopy := append([]byte(nil), oldPage...)

			// Rewrite every row, which changes many pages.
			mustExecT(t, db, "UPDATE t SET b = 'rewritten-' || b")
			after := db.gens.pin()
			defer db.gens.unpin(after)
			newPage, err := db.pageViewGen(probe, after)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(oldCopy, newPage) {
				t.Fatalf("%s: page %d reads the same bytes after a rewrite", mode, probe)
			}
			// The pinned generation still serves the bytes it started with, even
			// though the cache and the file have the new ones.
			again, err := db.pageViewGen(probe, before)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(oldCopy, again) {
				t.Fatalf("%s: the pinned generation changed after the commit", mode)
			}
			// The current state agrees with what the engine reads without a pin.
			cur, err := db.pageView(probe)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(cur, newPage) {
				t.Fatalf("%s: the current view disagrees with the pinned-new view", mode)
			}
		})
	}
}
