package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

// benchOrder builds a table with an integer and a text column that no index covers, so the
// sort has to do the work, and then times the query.
func benchOrder(b *testing.B, query string) {
	dir := b.TempDir()
	db, err := Create(filepath.Join(dir, "o.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, n INT, s TEXT)"); err != nil {
		b.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t(n, s) VALUES(?, ?)")
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 20000; i++ {
		if _, err := st.Exec(int64((i*7919)%20011), "s"+strconv.Itoa((i*104729)%20011)); err != nil {
			b.Fatal(err)
		}
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	// Warm the page cache and the plan.
	rows, err := db.Query(query)
	if err != nil {
		b.Fatal(err)
	}
	for rows.Next() {
		_ = rows.Values()
	}
	rows.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := db.Query(query)
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
			_ = rows.Values()
		}
		if err := rows.Err(); err != nil {
			b.Fatal(err)
		}
		rows.Close()
	}
}

func BenchmarkOrderByInt(b *testing.B)  { benchOrder(b, "SELECT a, n FROM t ORDER BY n") }
func BenchmarkOrderByText(b *testing.B) { benchOrder(b, "SELECT a, s FROM t ORDER BY s") }
func BenchmarkOrderLimit(b *testing.B)  { benchOrder(b, "SELECT a, n FROM t ORDER BY n LIMIT 10") }
