package sqlite

import "testing"

// TestWALIndexRoundTrip builds a region larger than one hash block and reads it back. The first
// block holds 4062 frames and each later block 4096, so this also checks that a frame's hash slot
// and its page map entry are found in the block the C library would use.
func TestWALIndexRoundTrip(t *testing.T) {
	frames := make(map[uint32]uint32)
	const n = 9000
	for f := uint32(1); f <= n; f++ {
		// Deterministic pages, with some pages reused as a real WAL does.
		frames[f] = (f*7)%1500 + 1
	}
	h := walIndexHeader{
		Version:     walIndexVersion,
		Change:      3,
		IsInit:      true,
		BigEndCksum: true,
		PageSize:    4096,
		MXFrame:     n,
		NPage:       1500,
		FrameCksum:  [2]uint32{1, 2},
		Salt:        [2]uint32{3, 4},
	}
	raw, err := buildWALIndex(h, frames)
	if err != nil {
		t.Fatal(err)
	}
	got, pages, err := parseWALIndex(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.MXFrame != n || got.PageSize != 4096 || got.Salt != h.Salt || got.FrameCksum != h.FrameCksum {
		t.Fatalf("header %+v", got)
	}
	if len(pages) != n {
		t.Fatalf("read %d frame entries, want %d", len(pages), n)
	}
	for f := uint32(1); f <= n; f++ {
		if pages[f] != frames[f] {
			t.Fatalf("frame %d maps to page %d, want %d", f, pages[f], frames[f])
		}
	}
	// Rebuilding from the parsed header reproduces the same bytes.
	again, err := buildWALIndex(got, pages)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != len(raw) {
		t.Fatalf("rebuilt %d bytes, want %d", len(again), len(raw))
	}
	for i := range raw {
		if again[i] != raw[i] {
			t.Fatalf("byte %d differs after a round trip", i)
		}
	}
}
