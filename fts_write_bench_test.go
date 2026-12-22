package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

// BenchmarkFTSOneDocPerTransaction times the normal application write path for a
// full text table: one document per autocommit transaction. The index must append a
// segment rather than rebuild, or the cost grows with the table.
func BenchmarkFTSOneDocPerTransaction(b *testing.B) {
	for _, n := range []int{500, 2000, 5000} {
		b.Run("docs"+strconv.Itoa(n), func(b *testing.B) {
			db, err := Create(filepath.Join(b.TempDir(), "ft.db"), Options{})
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("CREATE VIRTUAL TABLE ft USING fts5(body)"); err != nil {
				b.Fatal(err)
			}
			st, err := db.Prepare("INSERT INTO ft(body) VALUES(?)")
			if err != nil {
				b.Fatal(err)
			}
			for i := 0; i < n; i++ {
				if _, err := st.Exec("document " + strconv.Itoa(i) + " alpha beta gamma"); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := st.Exec("later document " + strconv.Itoa(i)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
