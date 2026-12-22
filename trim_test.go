package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// The TRTR block scan must agree with the byte loop for every length and for
// tails that end anywhere in or after the first 256-byte block.
func TestTrimRightTable(t *testing.T) {
	full := strings.Repeat("a", 1024)
	for _, n := range []int{0, 1, 255, 256, 257, 511, 512, 700, 1024} {
		for _, trail := range []int{0, 1, 255, 256, 257, 400} {
			if trail > n {
				continue
			}
			text := full[:n-trail] + strings.Repeat(" ", trail)
			got := trimRightTable(text, &notSpaceTable)
			want := strings.TrimRight(text, " ")
			if got != want {
				t.Fatalf("len %d trail %d: %q, want %q", n, trail, got, want)
			}
			// A string of only spaces trims to nothing.
			only := strings.Repeat(" ", n)
			if got := trimRightTable(only, &notSpaceTable); got != "" {
				t.Fatalf("len %d all spaces: %q", n, got)
			}
		}
	}
	// rtrim() and the RTRIM collation use the same helper.
	db, err := Create(filepath.Join(t.TempDir(), "t.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	long := full[:600] + "   "
	if got := strings.TrimSpace(queryText(t, db, "SELECT rtrim('"+long+"')")); got != full[:600] {
		t.Fatalf("rtrim: %d bytes", len(got))
	}
	if got := strings.TrimSpace(queryText(t, db, "SELECT length(rtrim('"+long+"', ' '))")); got != "600" {
		t.Fatalf("rtrim length: %q", got)
	}
}

// The left scan must agree with strings.TrimLeft for every length and for a run
// of spaces that starts anywhere around the first block.
func TestTrimLeftTable(t *testing.T) {
	full := strings.Repeat("a", 1024)
	for _, n := range []int{0, 1, 255, 256, 257, 511, 512, 700, 1024} {
		for _, lead := range []int{0, 1, 255, 256, 257, 400} {
			if lead > n {
				continue
			}
			text := strings.Repeat(" ", lead) + full[:n-lead]
			got := trimLeftTable(text, &notSpaceTable)
			want := strings.TrimLeft(text, " ")
			if got != want {
				t.Fatalf("len %d lead %d: %q, want %q", n, lead, got, want)
			}
			only := strings.Repeat(" ", n)
			if got := trimLeftTable(only, &notSpaceTable); got != "" {
				t.Fatalf("len %d all spaces: %q", n, got)
			}
		}
	}
	db, err := Create(filepath.Join(t.TempDir(), "l.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	long := strings.Repeat(" ", 300) + full[:600] + strings.Repeat(" ", 120)
	for _, q := range []string{
		"SELECT length(ltrim('" + long + "'))",
		"SELECT length(trim('" + long + "'))",
		"SELECT length(rtrim(ltrim('" + long + "')))",
		"SELECT length(ltrim('   '))",
		"SELECT length(trim(''))",
	} {
		got := strings.TrimSpace(queryText(t, db, q))
		switch {
		case strings.Contains(q, "'   '"), strings.Contains(q, "''"):
			if got != "0" {
				t.Fatalf("%s: %q", q, got)
			}
		case strings.HasPrefix(q, "SELECT length(trim("):
			if got != "600" {
				t.Fatalf("%s: %q", q, got)
			}
		default:
			if got != "600" && got != "720" {
				t.Fatalf("%s: %q", q, got)
			}
		}
	}
}

func BenchmarkTrimLeft(b *testing.B) {
	texts := []string{strings.Repeat(" ", 400) + strings.Repeat("x", 600), strings.Repeat(" ", 12) + strings.Repeat("x", 16)}
	for _, text := range texts {
		b.Run("go", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_ = strings.TrimLeft(text, " ")
			}
		})
		b.Run("table", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_ = trimLeftTable(text, &notSpaceTable)
			}
		})
	}
}

func BenchmarkTrimRight(b *testing.B) {
	texts := []string{strings.Repeat("x", 16) + "    ", strings.Repeat("x", 1024) + strings.Repeat(" ", 200)}
	for _, text := range texts {
		b.Run("go", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_ = strings.TrimRight(text, " ")
			}
		})
		b.Run("table", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_ = trimRightTable(text, &notSpaceTable)
			}
		})
	}
}
