package sqlite

import (
	"fmt"
	"path/filepath"
	"testing"
)

// BenchmarkInsertRowsTx times only the INSERT statements of 20 000 rows, one
// transaction, without the commit, which is what the cross-engine benchmark
// compares.
func BenchmarkInsertRowsTx(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "ins.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		tx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		st, err := tx.Prepare("INSERT INTO t VALUES(NULL,?,?)")
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		for j := 0; j < 20000; j++ {
			if _, err := st.Exec("some value", float64(j)); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		st.Close()
		if err := tx.Rollback(); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

// BenchmarkUpdateRowsTx times only the UPDATE statements of 20 000 rows.
func BenchmarkUpdateRowsTx(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "upd.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"); err != nil {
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
	for j := 0; j < 20000; j++ {
		if _, err := ins.Exec("some value", float64(j)); err != nil {
			b.Fatal(err)
		}
	}
	ins.Close()
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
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
		for j := 0; j < 20000; j++ {
			if _, err := st.Exec("changed", int64(j+1)); err != nil {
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
}

// BenchmarkInsertTxCommit times 20 000 inserts together with the commit, which is what
// a batch load pays: the journal write, the page stores and the sync. Each iteration
// fills a table of its own, so no cleanup is measured.
func BenchmarkInsertTxCommit(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "ic.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if _, err := db.Exec(fmt.Sprintf("CREATE TABLE t%d(a INTEGER PRIMARY KEY, b TEXT, c REAL)", i)); err != nil {
			b.Fatal(err)
		}
		tx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		st, err := tx.Prepare(fmt.Sprintf("INSERT INTO t%d VALUES(NULL,?,?)", i))
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		for j := 0; j < 20000; j++ {
			if _, err := st.Exec("some value", float64(j)); err != nil {
				b.Fatal(err)
			}
		}
		st.Close()
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkUpdateFloor measures what one UPDATE statement costs when no row matches,
// which is the per-statement overhead (dispatch, argument binding, the seek) with no
// row work. It is the number to move before touching the row path: a fixed cost above
// the C library's entire per-statement cost cannot be recovered later.
func BenchmarkUpdateFloor(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "floor.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"); err != nil {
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
	for j := 0; j < 20000; j++ {
		if _, err := ins.Exec("some value", float64(j)); err != nil {
			b.Fatal(err)
		}
	}
	ins.Close()
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.Run("no-match", func(b *testing.B) {
		utx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		defer utx.Rollback()
		st, err := utx.Prepare("UPDATE t SET b=? WHERE a=?")
		if err != nil {
			b.Fatal(err)
		}
		defer st.Close()
		b.ResetTimer()
		for j := 0; j < b.N; j++ {
			if _, err := st.Exec("changed", int64(-1)); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("one-row", func(b *testing.B) {
		utx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		defer utx.Rollback()
		st, err := utx.Prepare("UPDATE t SET b=? WHERE a=?")
		if err != nil {
			b.Fatal(err)
		}
		defer st.Close()
		b.ResetTimer()
		for j := 0; j < b.N; j++ {
			if _, err := st.Exec("changed", int64(j%20000)+1); err != nil {
				b.Fatal(err)
			}
		}
	})
}
