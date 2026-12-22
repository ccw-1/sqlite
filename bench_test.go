package sqlite

import (
	"path/filepath"
	"testing"
)

func BenchmarkInsertBatch(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench.db")
	db, err := Create(path, Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.CreateTable("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		for j := 0; j < 1000; j++ {
			if _, err := tx.Insert("t", Null(), Text("value"), Float(1.5)); err != nil {
				b.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScan(b *testing.B) {
	path := filepath.Join(b.TempDir(), "scan.db")
	db, err := Create(path, Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.CreateTable("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"); err != nil {
		b.Fatal(err)
	}
	tx, _ := db.Begin()
	for i := 0; i < 20000; i++ {
		if _, err := tx.Insert("t", Null(), Text("some value"), Float(float64(i))); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	tab, _ := db.Table("t")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		n := 0
		if err := db.ScanTable(tab, func(_ int64, _ []Value) error { n++; return nil }); err != nil {
			b.Fatal(err)
		}
		if n != 20000 {
			b.Fatal(n)
		}
	}
}

// BenchmarkRowidLookup measures a point lookup on the rowid, which the range
// planner turns into a b-tree seek instead of a table scan.
func BenchmarkRowidLookup(b *testing.B) {
	path := filepath.Join(b.TempDir(), "rid.db")
	db, err := Create(path, Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		b.Fatal(err)
	}
	tx, _ := db.Begin()
	for i := 0; i < 20000; i++ {
		if _, err := tx.Insert("t", Null(), Text("value")); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := db.Query("SELECT b FROM t WHERE a=?", 20000-i%20000)
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
		}
		rows.Close()
	}
}

func BenchmarkJoinRowid(b *testing.B) {
	path := filepath.Join(b.TempDir(), "join.db")
	db, err := Create(path, Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	const n = 20000
	if _, err := db.Exec("CREATE TABLE u(k INTEGER PRIMARY KEY, x REAL); CREATE TABLE v(k INTEGER PRIMARY KEY, x REAL)"); err != nil {
		b.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := tx.Insert("u", Int(int64(i+1)), Float(float64(i))); err != nil {
			b.Fatal(err)
		}
		if _, err := tx.Insert("v", Int(int64(i+1)), Float(float64(i)*2)); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := db.Query("SELECT count(*), sum(v.x) FROM u JOIN v ON v.k=u.k")
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
			_ = rows.Values()
		}
		rows.Close()
	}
}

func BenchmarkUpdateRowid(b *testing.B) {
	path := filepath.Join(b.TempDir(), "upd.db")
	db, err := Create(path, Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	const n = 20000
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"); err != nil {
		b.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := tx.Insert("t", Int(int64(i+1)), Text("some value"), Float(float64(i))); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for k := 0; k < b.N; k++ {
		tx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		st, err := tx.Prepare("UPDATE t SET b=? WHERE a=?")
		if err != nil {
			b.Fatal(err)
		}
		for i := 0; i < n; i++ {
			if _, err := st.Exec("changed", int64(i+1)); err != nil {
				b.Fatal(err)
			}
		}
		if err := st.Close(); err != nil {
			b.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInsertMany(b *testing.B) {
	path := filepath.Join(b.TempDir(), "ins.db")
	db, err := Create(path, Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for k := 0; k < b.N; k++ {
		tx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		st, err := tx.Prepare("INSERT INTO t VALUES(NULL,?,?)")
		if err != nil {
			b.Fatal(err)
		}
		for i := 0; i < 20000; i++ {
			if _, err := st.Exec("some value", float64(i)); err != nil {
				b.Fatal(err)
			}
		}
		if err := st.Close(); err != nil {
			b.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}
