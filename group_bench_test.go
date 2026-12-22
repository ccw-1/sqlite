package sqlite

import (
	"fmt"
	"path/filepath"
	"testing"
)

// BenchmarkGroupByInt groups 20 000 rows by one integer expression, which is the shape that
// takes the integer-key path in the group builder.
func BenchmarkGroupByInt(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "g.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)"); err != nil {
		b.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t VALUES(?,?,?)")
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 20000; i++ {
		if _, err := st.Exec(int64(i+1), fmt.Sprintf("name-%d", i%97), int64(i%1000)); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	stm, err := db.Prepare("SELECT CAST(c AS INTEGER)%10, count(*), sum(c) FROM t GROUP BY 1")
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := stm.Query()
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
			rows.Values()
		}
		if err := rows.Err(); err != nil {
			b.Fatal(err)
		}
		rows.Close()
	}
}

// BenchmarkGroupByText groups by a text column, which keeps the encoded key path.
func BenchmarkGroupByText(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "gt.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)"); err != nil {
		b.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t VALUES(?,?,?)")
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 20000; i++ {
		if _, err := st.Exec(int64(i+1), fmt.Sprintf("name-%d", i%97), int64(i%1000)); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	stm, err := db.Prepare("SELECT b, count(*), sum(c) FROM t GROUP BY b")
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := stm.Query()
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
			rows.Values()
		}
		if err := rows.Err(); err != nil {
			b.Fatal(err)
		}
		rows.Close()
	}
}
