package sqlite

import (
	"path/filepath"
	"testing"
)

// BenchmarkLookupAutocommit mirrors the benchcmp "lookup" workload: a prepared
// point lookup that runs as its own transaction, 20 000 times. It measures
// per-statement overhead, which is where the remaining difference from C lives.
func BenchmarkLookupAutocommit(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "lk.db"), Options{})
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
	for i := 0; i < 20000; i++ {
		if _, err := ins.Exec("some value", float64(i)); err != nil {
			b.Fatal(err)
		}
	}
	ins.Close()
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	if _, err := db.Exec("CREATE INDEX ti ON t(c)"); err != nil {
		b.Fatal(err)
	}
	st, err := db.Prepare("SELECT b FROM t WHERE c=?")
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := st.Query(float64(i % 20000))
		if err != nil {
			b.Fatal(err)
		}
		if rows.Next() {
			_ = len(rows.Values()[0].Bytes)
		}
		rows.Close()
	}
}
