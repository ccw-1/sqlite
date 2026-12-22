package sqlite

import (
	"fmt"
	"path/filepath"
	"testing"
)

// A RETURNING statement binds its parameters instead of having them spliced into
// the SQL text, so a prepared statement keeps one plan for every execution.
func TestReturningBindsParameters(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "r.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	// Values that would break a naive splice, and a binding that repeats.
	for _, c := range []struct {
		sql  string
		args []any
		want string
	}{
		{"INSERT INTO t(b) VALUES(?) RETURNING a, b", []any{"one"}, "1|one"},
		{"INSERT INTO t(b) VALUES(?) RETURNING a, b", []any{"two'q?"}, "2|two'q?"},
		{"INSERT INTO t(b) VALUES(?) RETURNING a, b", []any{"-- not a comment"}, "3|-- not a comment"},
		{"UPDATE t SET b = ? WHERE a = ? RETURNING a, b", []any{"upd", 1}, "1|upd"},
		{"DELETE FROM t WHERE a = ? RETURNING a, b", []any{2}, "2|two'q?"},
	} {
		rows, err := db.Query(c.sql, c.args...)
		if err != nil {
			t.Fatalf("%s %v: %v", c.sql, c.args, err)
		}
		if got := trimRows(rowsTextSQLite(collect(t, rows))); got != c.want {
			t.Fatalf("%s %v = %q, want %q", c.sql, c.args, got, c.want)
		}
	}
	// Inside an explicit transaction the same statement binds.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query("INSERT INTO t(b) VALUES(?) RETURNING b", "tx")
	if err != nil {
		t.Fatal(err)
	}
	if got := trimRows(rowsTextSQLite(collect(t, rows))); got != "tx" {
		t.Fatalf("transaction insert = %q", got)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// A prepared statement runs many times with one plan.
	st, err := db.Prepare("INSERT INTO t(b) VALUES(?) RETURNING a, b")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		rows, err := st.Query("p")
		if err != nil {
			t.Fatal(err)
		}
		if got := trimRows(rowsTextSQLite(collect(t, rows))); len(got) < 2 || got[len(got)-2:] != "|p" {
			t.Fatalf("prepared %d = %q", i, got)
		}
	}
	// A statement without RETURNING is unchanged.
	if _, err := db.ExecArgs("INSERT INTO t(b) VALUES(?)", "plain"); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t")); got != "7" {
		t.Fatalf("count = %q", got)
	}
}

func trimRows(s string) string {
	for len(s) > 0 && s[len(s)-1] == '\n' {
		s = s[:len(s)-1]
	}
	return s
}

func BenchmarkReturningInsert(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "r.db"), Options{})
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
	b.Cleanup(func() { tx.Rollback() })
	st := txStmt(b, tx, "INSERT INTO t(b) VALUES(?) RETURNING a")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := st.Query("value")
		if err != nil {
			b.Fatal(err)
		}
		rows.Close()
	}
}

func txStmt(tb testing.TB, tx *Tx, sql string) *Stmt {
	tb.Helper()
	st, err := tx.Prepare(sql)
	if err != nil {
		tb.Fatal(err)
	}
	return st
}

func BenchmarkReturningSpliced(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "r.db"), Options{})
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
	b.Cleanup(func() { tx.Rollback() })
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := tx.Query(fmt.Sprintf("INSERT INTO t(b) VALUES('%d') RETURNING a", i))
		if err != nil {
			b.Fatal(err)
		}
		rows.Close()
	}
}
