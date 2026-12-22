package sqlite

import (
	"path/filepath"
	"testing"
)

// BenchmarkWideTableScan times reading a seven-column table three ways. It is the
// measurement that decided against a per-statement column mask: the materialised
// path spends its time copying the rows it keeps, not decoding their records, and
// the streamed path is already about twice as fast.
func BenchmarkWideTableScan(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "wide.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT, d REAL, e BLOB, f TEXT, g INT); BEGIN"); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 20000; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(NULL,?,?,?,?,?,?)",
			"some text value", i, float64(i), []byte("blob value"), "more text", i*2); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		b.Fatal(err)
	}
	b.Run("one-column", func(b *testing.B) {
		benchScan(b, db, "SELECT c FROM t", false)
	})
	b.Run("one-column-stream", func(b *testing.B) {
		benchScan(b, db, "SELECT c FROM t", true)
	})
	b.Run("one-column-expr", func(b *testing.B) {
		benchScan(b, db, "SELECT c+1 FROM t", false)
	})
	b.Run("two-column", func(b *testing.B) {
		benchScan(b, db, "SELECT c,a FROM t", false)
	})
	b.Run("one-column-filter", func(b *testing.B) {
		benchScan(b, db, "SELECT c FROM t WHERE c>100", false)
	})
	b.Run("count-filter", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE c>100", false)
	})
	b.Run("count-between", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE c BETWEEN 100 AND 200", false)
	})
	b.Run("count-is-null", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE b IS NULL", false)
	})
	b.Run("count-like", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE b LIKE 'some%'", false)
	})
	b.Run("count-glob", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE b GLOB 'some*'", false)
	})
	b.Run("count-in", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE c IN (100,200,300)", false)
	})
	b.Run("count-not-in", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE c NOT IN (100,200,300)", false)
	})
	b.Run("count-in-null", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE c IN (100,NULL)", false)
	})
	b.Run("count-is-distinct", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE c IS NOT DISTINCT FROM 100", false)
	})
	b.Run("count-is-not-distinct", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE c IS DISTINCT FROM 100", false)
	})
	b.Run("count-column-compare", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE c <= d", false)
	})
	b.Run("count-between-col-bound", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE c BETWEEN d AND 100000", false)
	})
	b.Run("count-between-two-cols", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE c BETWEEN d AND d", false)
	})
	b.Run("one-column-order", func(b *testing.B) {
		benchScan(b, db, "SELECT c FROM t WHERE c>100 ORDER BY c DESC LIMIT 100", false)
	})
	b.Run("all-columns-order", func(b *testing.B) {
		benchScan(b, db, "SELECT a,b,c,d,e,f,g FROM t WHERE c>100 ORDER BY c DESC LIMIT 100", false)
	})
	b.Run("rowid-order", func(b *testing.B) {
		benchScan(b, db, "SELECT c FROM t WHERE c>100 ORDER BY a DESC LIMIT 100", false)
	})
	b.Run("rowid-range", func(b *testing.B) {
		benchScan(b, db, "SELECT c FROM t WHERE a>19900", false)
	})
	b.Run("rowid-range-order", func(b *testing.B) {
		benchScan(b, db, "SELECT c FROM t WHERE a>19900 ORDER BY c DESC LIMIT 10", false)
	})
	b.Run("rowid-range-count", func(b *testing.B) {
		benchScan(b, db, "SELECT count(*) FROM t WHERE a>19900", false)
	})
	b.Run("all-columns", func(b *testing.B) {
		benchScan(b, db, "SELECT a,b,c,d,e,f,g FROM t", false)
	})
	b.Run("all-columns-stream", func(b *testing.B) {
		benchScan(b, db, "SELECT a,b,c,d,e,f,g FROM t", true)
	})
}

func benchScan(b *testing.B, db *DB, query string, stream bool) {
	b.Helper()
	for i := 0; i < b.N; i++ {
		var rows *Rows
		var err error
		if stream {
			rows, err = db.QueryStream(query)
		} else {
			rows, err = db.Query(query)
		}
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
		}
		rows.Close()
	}
}
