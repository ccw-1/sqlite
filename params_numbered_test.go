package sqlite

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestNumberedParameters covers ?NNN placeholders: they bind by index rather than being
// substituted into the text and re-parsed, they keep their number where a statement is
// parsed in pieces, and a bare ? after them takes the next number, as in the C library.
func TestNumberedParameters(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "np.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'x'),(2,'y'),(3,'z')")
	cases := []struct {
		sql  string
		args []any
		want string
	}{
		// The same number used twice is one placeholder.
		{"SELECT b FROM t WHERE a = ?1 OR a = ?1", []any{int64(2)}, "y"},
		// Numbers may be out of order.
		{"SELECT b FROM t WHERE a = ?2 AND b = ?1", []any{"x", int64(1)}, "x"},
		// A bare ? takes the number after the greatest used.
		{"SELECT ?1, ?", []any{int64(1), int64(2)}, "1|2"},
		{"SELECT ?", []any{int64(7)}, "7"},
		{"SELECT b FROM t WHERE a IN (?3, ?1) ORDER BY a", []any{int64(1), nil, int64(3)}, "x\nz"},
		{"SELECT count(*) FROM t WHERE a > ?1", []any{int64(1)}, "2"},
		// A compound runs its arms as separate statements, so the arguments are substituted.
		{"SELECT ?1 UNION SELECT ?1", []any{int64(5)}, "5"},
		{"SELECT ? UNION SELECT ?", []any{int64(5), int64(6)}, "5\n6"},
		// A WITH clause keeps its numbering too.
		{"WITH c(x) AS (SELECT ?1) SELECT x FROM c", []any{int64(9)}, "9"},
	}
	for _, c := range cases {
		st, err := db.Prepare(c.sql)
		if err != nil {
			t.Fatalf("%s: prepare: %v", c.sql, err)
		}
		rows, err := st.Query(c.args...)
		if err != nil {
			st.Close()
			t.Fatalf("%s: %v", c.sql, err)
		}
		got := strings.TrimSpace(rowsTextSQLite(collect(t, rows)))
		st.Close()
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.sql, got, c.want)
		}
	}
	// Explicit numbers work in DML as well.
	upd, err := db.Prepare("UPDATE t SET b = ?2 WHERE a = ?1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := upd.Exec(int64(1), "updated"); err != nil {
		t.Fatalf("UPDATE with explicit numbers: %v", err)
	}
	upd.Close()
	if got := trimRows(queryText(t, db, "SELECT b FROM t WHERE a = 1")); got != "updated" {
		t.Fatalf("the DML with explicit numbers wrote %q", got)
	}
	// The number of arguments must match the greatest placeholder, as in the C library.
	for _, c := range []struct {
		sql  string
		args []any
	}{
		{"SELECT ?5", []any{int64(1)}},
		{"SELECT ?1", []any{int64(1), int64(2)}},
	} {
		st, err := db.Prepare(c.sql)
		if err != nil {
			continue
		}
		_, err = st.Query(c.args...)
		st.Close()
		if err == nil {
			t.Errorf("%s with %d arguments was accepted", c.sql, len(c.args))
		}
	}
}

// TestNumberedParameterCost is a guard on the reason for binding ?NNN at all: a prepared
// statement with a numbered placeholder must not cost more than one with a bare ?.
func TestNumberedParameterCost(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "npc.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?)", int64(i+1), fmt.Sprintf("v%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	allocs := func(sql string) float64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		st, err := db.Prepare(sql)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 200; i++ {
			rows, err := st.Query(int64(i%200) + 1)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				rows.Values()
			}
			rows.Close()
		}
		st.Close()
		runtime.ReadMemStats(&after)
		return float64(after.Mallocs - before.Mallocs)
	}
	bare, numbered := allocs("SELECT b FROM t WHERE a = ?"), allocs("SELECT b FROM t WHERE a = ?1")
	if numbered > bare*1.2 {
		t.Fatalf("a numbered placeholder allocates %.0f times against %.0f for a bare one; it is being re-parsed", numbered, bare)
	}
}

// BenchmarkNumberedParam measures a prepared point lookup with a bare ? and with ?1. The
// numbered form used to be substituted into the text and re-parsed for every execution,
// which cost about 30% more and twice the allocations.
func BenchmarkNumberedParam(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "npb.db"), Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		b.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	ins, err := tx.Prepare("INSERT INTO t VALUES(?,?)")
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 20000; i++ {
		if _, err := ins.Exec(int64(i+1), fmt.Sprintf("v%d", i)); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	run := func(b *testing.B, sql string) {
		st, err := db.Prepare(sql)
		if err != nil {
			b.Fatal(err)
		}
		defer st.Close()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rows, err := st.Query(int64(i%20000) + 1)
			if err != nil {
				b.Fatal(err)
			}
			for rows.Next() {
				rows.Values()
			}
			rows.Close()
		}
	}
	b.Run("bare", func(b *testing.B) { run(b, "SELECT b FROM t WHERE a = ?") })
	b.Run("numbered", func(b *testing.B) { run(b, "SELECT b FROM t WHERE a = ?1") })
}
