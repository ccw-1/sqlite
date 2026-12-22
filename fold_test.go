package sqlite

import (
	"strconv"
	"strings"
	"testing"
)

// The TR-based folder must agree with the portable loop on every byte value.
func TestFoldASCIIInPlace(t *testing.T) {
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	want := make([]byte, 256)
	copy(want, all)
	for i := range want {
		if want[i] >= 'A' && want[i] <= 'Z' {
			want[i] += 'a' - 'A'
		}
	}
	got := make([]byte, 256)
	copy(got, all)
	foldASCIIInPlace(got)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("byte %#x folded to %#x, want %#x", all[i], got[i], want[i])
		}
	}
	// Lengths around and across the 256-byte block boundary.
	for _, n := range []int{0, 1, 255, 256, 257, 511, 512, 513, 1000} {
		src := strings.Repeat("AbC-", n/4+2)[:n]
		b := []byte(src)
		foldASCIIInPlace(b)
		if got, want := string(b), strings.ToLower(src); got != want {
			t.Fatalf("length %d: %q, want %q", n, got, want)
		}
	}
	if got := asciiFold("Some TEXT value"); got != "some text value" {
		t.Fatalf("asciiFold: %q", got)
	}
	if n := translateBlocks(make([]byte, 10), &foldTable); n != 0 && n != 10 {
		t.Fatalf("short slice reported %d bytes folded", n)
	}
}

func BenchmarkFoldASCII(b *testing.B) {
	for _, n := range []int{8, 64, 256, 1024} {
		src := strings.Repeat("AbCdEfGh", n/8+1)[:n]
		b.Run("tr/n"+strconv.Itoa(n), func(b *testing.B) {
			b.SetBytes(int64(n))
			for i := 0; i < b.N; i++ {
				_ = asciiFold(src)
			}
		})
		b.Run("go/n"+strconv.Itoa(n), func(b *testing.B) {
			b.SetBytes(int64(n))
			for i := 0; i < b.N; i++ {
				_ = asciiFoldGo(src)
			}
		})
	}
}

// asciiFoldGo is the portable folder behind the benchmark.
func asciiFoldGo(s string) string {
	b := []byte(s)
	foldASCIIGo(b)
	return string(b)
}
