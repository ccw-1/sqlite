package sqlite

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func streamTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Create(filepath.Join(t.TempDir(), "s.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(NULL,?,?)", "row"+strconv.Itoa(i), float64(i)/2); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	return db
}

// QueryStream must return exactly what Query returns for every shape it can
// stream, and fall back to the same answer for the shapes it cannot.
func TestQueryStreamMatchesQuery(t *testing.T) {
	db := streamTestDB(t)
	defer db.Close()
	queries := []string{
		"SELECT a, b, c FROM t",
		"SELECT b FROM t",
		"SELECT a, b FROM t WHERE a > 100",
		"SELECT b, a FROM t WHERE c < 3 ORDER BY a LIMIT 7",
		"SELECT a FROM t LIMIT 5 OFFSET 3",
		"SELECT a FROM t LIMIT 0",
		"SELECT count(*) FROM t",
		"SELECT DISTINCT b FROM t LIMIT 4",
		"SELECT a * 2 + 1 AS d, b || '!' FROM t LIMIT 6",
		"SELECT a, b, c FROM t WHERE b LIKE 'row1%'",
		"SELECT * FROM t WHERE a = 42",
		"SELECT a FROM t WHERE a = 42 AND b = 'row41'",
	}
	for _, q := range queries {
		want := strings.TrimSpace(rowsText(collect(t, mustQuery(t, db, q))))
		rows, err := db.QueryStream(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		if got != want {
			t.Fatalf("%s:\n got %q\nwant %q", q, got, want)
		}
	}
}

func mustQuery(t *testing.T, db *DB, q string) *Rows {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return rows
}

// The read lock is held until the rows are drained or closed, and a write is
// refused before that and works after it.
func TestQueryStreamHoldsTheLockUntilClosed(t *testing.T) {
	db := streamTestDB(t)
	defer db.Close()
	rows, err := db.QueryStream("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatal("no first row")
	}
	if _, err := db.Exec("INSERT INTO t VALUES(NULL, 'x', 0)"); err == nil {
		t.Fatal("write succeeded with an open stream")
	} else if !strings.Contains(err.Error(), "locked") && !strings.Contains(err.Error(), "busy") {
		t.Fatalf("write error: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES(NULL, 'x', 0)"); err != nil {
		t.Fatalf("write after close: %v", err)
	}
	// Draining to the end releases it too.
	rows, err = db.QueryStream("SELECT a FROM t LIMIT 2")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES(NULL, 'y', 0)"); err != nil {
		t.Fatalf("write after draining: %v", err)
	}
	rows.Close()
}

// Closing twice is harmless and Values is empty after the end.
func TestQueryStreamCloseTwice(t *testing.T) {
	db := streamTestDB(t)
	defer db.Close()
	rows, err := db.QueryStream("SELECT a FROM t LIMIT 1")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatal("no row")
	}
	if got := len(rows.Values()); got != 1 {
		t.Fatalf("values %d", got)
	}
	for rows.Next() {
	}
	if rows.Values() != nil {
		t.Fatal("values after the end")
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkQueryStream(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "b.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL); BEGIN"); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 20000; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(NULL,?,?)", "some value", float64(i)); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		b.Fatal(err)
	}
	b.Run("query", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			rows, err := db.Query("SELECT a,b,c FROM t")
			if err != nil {
				b.Fatal(err)
			}
			for rows.Next() {
			}
			rows.Close()
		}
	})
	b.Run("stream", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			rows, err := db.QueryStream("SELECT a,b,c FROM t")
			if err != nil {
				b.Fatal(err)
			}
			for rows.Next() {
			}
			rows.Close()
		}
	})
	b.Run("stream-limit10", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			rows, err := db.QueryStream("SELECT a,b,c FROM t LIMIT 10")
			if err != nil {
				b.Fatal(err)
			}
			for rows.Next() {
			}
			rows.Close()
		}
	})
}

// An encoded scan must return the same rows as the materialising path for the
// shapes it takes, including a generated column and an aliased rowid. The
// reference adds a WHERE that is always true, which keeps it on the
// materialising path and in the same row order.
func TestRawScanMatchesQuery(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "r.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, g INT GENERATED ALWAYS AS (length(b)) VIRTUAL); BEGIN"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if _, err := db.ExecArgs("INSERT INTO t(b) VALUES(?)", strings.Repeat("x", i%5+1)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	pairs := [][2]string{
		{"SELECT a, b, g FROM t", "SELECT a, b, g FROM t WHERE a >= 0"},
		{"SELECT g, b FROM t", "SELECT g, b FROM t WHERE a >= 0"},
		{"SELECT rowid, a, b FROM t", "SELECT rowid, a, b FROM t WHERE rowid > 0"},
		{"SELECT a * 2 AS d FROM t", "SELECT a * 2 AS d FROM t WHERE a >= 0"},
		{"SELECT b || '!' FROM t", "SELECT b || '!' FROM t WHERE a >= 0"},
		{"SELECT a, b, g FROM t LIMIT 5", "SELECT a, b, g FROM t WHERE a >= 0 LIMIT 5"},
		{"SELECT a, b, g FROM t LIMIT 5 OFFSET 3", "SELECT a, b, g FROM t WHERE a >= 0 LIMIT 5 OFFSET 3"},
		{"SELECT b, count(*) FROM t GROUP BY b", "SELECT b, count(*) FROM t WHERE a >= 0 GROUP BY b"},
	}
	for _, pair := range pairs {
		got := valuesOf(t, db, pair[0])
		want := valuesOf(t, db, pair[1])
		if len(got) != len(want) {
			t.Fatalf("%s: %d rows, reference %d", pair[0], len(got), len(want))
		}
		for i := range got {
			if len(got[i]) != len(want[i]) {
				t.Fatalf("%s row %d: %d values, reference %d", pair[0], i, len(got[i]), len(want[i]))
			}
			for j := range got[i] {
				if compareValues(got[i][j], want[i][j]) != 0 {
					t.Fatalf("%s row %d column %d: %v, reference %v", pair[0], i, j, got[i][j], want[i][j])
				}
			}
		}
	}
}

func valuesOf(t *testing.T, db *DB, q string) [][]Value {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	var out [][]Value
	for rows.Next() {
		out = append(out, append([]Value(nil), rows.Values()...))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

// BenchmarkQueryStreamSnapshot measures a WAL-mode stream, which reads a snapshot
// on a private handle instead of holding the read lock. It pays for opening that
// handle and for cold page reads, and buys a writer that never waits.
func BenchmarkQueryStreamSnapshot(b *testing.B) {
	path := filepath.Join(b.TempDir(), "snap.db")
	db, err := Create(path, Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA journal_mode=wal; CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL); BEGIN"); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 20000; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(NULL,?,?)", "some value", float64(i)); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := db.QueryStream("SELECT a,b,c FROM t")
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
		}
		rows.Close()
	}
}
