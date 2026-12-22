package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

// BenchmarkIndexedColumnUpdate times a single-row autocommit UPDATE that changes an
// indexed column: the shape that rebuilds a whole index per statement if the update
// marks the table dirty instead of moving its index entry.
func BenchmarkIndexedColumnUpdate(b *testing.B) {
	for _, n := range []int{2000, 8000, 32000} {
		b.Run("rows"+strconv.Itoa(n), func(b *testing.B) {
			db, err := Create(filepath.Join(b.TempDir(), "iu.db"), Options{})
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)"); err != nil {
				b.Fatal(err)
			}
			tx, err := db.Begin()
			if err != nil {
				b.Fatal(err)
			}
			ins, err := tx.Prepare("INSERT INTO t VALUES(NULL,?,?)")
			if err != nil {
				b.Fatal(err)
			}
			for i := 0; i < n; i++ {
				if _, err := ins.Exec("value"+strconv.Itoa(i), i); err != nil {
					b.Fatal(err)
				}
			}
			ins.Close()
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			if _, err := db.Exec("CREATE INDEX tb ON t(b)"); err != nil {
				b.Fatal(err)
			}
			st, err := db.Prepare("UPDATE t SET b=? WHERE a=?")
			if err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := st.Exec("changed"+strconv.Itoa(i%n), int64(i%n+1)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// The same updates inside one transaction, which removes the fsync noise.
func BenchmarkIndexedColumnUpdateInTx(b *testing.B) {
	for _, n := range []int{2000, 32000} {
		b.Run("rows"+strconv.Itoa(n), func(b *testing.B) {
			db, err := Create(filepath.Join(b.TempDir(), "iut.db"), Options{})
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)"); err != nil {
				b.Fatal(err)
			}
			tx, err := db.Begin()
			if err != nil {
				b.Fatal(err)
			}
			ins, _ := tx.Prepare("INSERT INTO t VALUES(NULL,?,?)")
			for i := 0; i < n; i++ {
				if _, err := ins.Exec("value"+strconv.Itoa(i), i); err != nil {
					b.Fatal(err)
				}
			}
			ins.Close()
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			if _, err := db.Exec("CREATE INDEX tb ON t(b)"); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for k := 0; k < b.N; k++ {
				b.StopTimer()
				utx, err := db.Begin()
				if err != nil {
					b.Fatal(err)
				}
				st, err := utx.Prepare("UPDATE t SET b=? WHERE a=?")
				if err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				for i := 0; i < 100; i++ {
					if _, err := st.Exec("changed"+strconv.Itoa(k)+"x"+strconv.Itoa(i), int64(i+1)); err != nil {
						b.Fatal(err)
					}
				}
				b.StopTimer()
				st.Close()
				if err := utx.Rollback(); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
		})
	}
}
