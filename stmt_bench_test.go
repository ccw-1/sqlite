package sqlite

import (
	"path/filepath"
	"testing"
)

// A prepared point lookup after the parser and the planner caches, measured as a
// per-statement figure: allocations here are the review's P3 (the remaining AST
// clone).
func BenchmarkPreparedPointLookup(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "p.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	if _, err := tx.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT, d REAL)"); err != nil {
		b.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t VALUES(?,?,?,?)")
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		if _, err := st.Exec(int64(i+1), "value", i, float64(i)/3); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := tx.Exec("CREATE INDEX tb ON t(b)"); err != nil {
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	q, err := db.Prepare("SELECT c, d FROM t WHERE a = ?")
	if err != nil {
		b.Fatal(err)
	}
	defer q.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := q.Query(int64(i%5000 + 1))
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
		}
		rows.Close()
	}
}

// BenchmarkCloneSelect is the per-statement copy of the parsed AST, which is what a
// resolved-plan cache would remove.
func BenchmarkCloneSelect(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "c.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT, d REAL)"); err != nil {
		b.Fatal(err)
	}
	sel, err := db.cachedSelect("SELECT c, d FROM t WHERE a = ?")
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if cloneSelect(sel) == nil {
			b.Fatal("clone returned nil")
		}
	}
}
