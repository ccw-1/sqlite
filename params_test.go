package sqlite

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// TestParamsSelect covers placeholders in SELECT statements.
func TestParamsSelect(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 50; i++ {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?,?)", i, "v"+string(rune('a'+i%26)), float64(i)/2); err != nil {
			t.Fatal(err)
		}
	}
	checks := []struct {
		sql  string
		args []any
		want string
	}{
		{"SELECT b FROM t WHERE a=?", []any{5}, "v" + string(rune('a'+5%26))},
		{"SELECT b FROM t WHERE a=?1", []any{5}, "v" + string(rune('a'+5%26))},
		{"SELECT count(*) FROM t WHERE a IN (?,?,?)", []any{1, 2, 3}, "3"},
		{"SELECT count(*) FROM t WHERE a BETWEEN ? AND ?", []any{10, 19}, "10"},
		{"SELECT ?", []any{7}, "7"},
		{"SELECT ?, ?", []any{1, "two"}, "1|two"},
		{"SELECT ? AS x, ? AS y", []any{1, 2}, "1|2"},
		{"SELECT b, ? FROM t WHERE a=?", []any{"extra", 3}, "v" + string(rune('a'+3%26)) + "|extra"},
		{"SELECT ?+?*2", []any{3, 4}, "11"},
		{"SELECT count(*) FROM t WHERE b LIKE ?", []any{"v%"}, "50"},
		{"SELECT count(*) FROM t WHERE c > ?", []any{10.0}, "30"},
		{"SELECT ? FROM t WHERE a=1", []any{"literal"}, "literal"},
		{"SELECT b FROM t WHERE a=? AND b=?", []any{5, "v" + string(rune('a'+5%26))}, "v" + string(rune('a'+5%26))},
		{"SELECT count(*) FROM t WHERE a=? OR a=?", []any{1, 2}, "2"},
	}
	for _, c := range checks {
		rows, err := db.Query(c.sql, c.args...)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != c.want {
			t.Errorf("%s %v: got %q want %q", c.sql, c.args, got, c.want)
		}
	}
	// Argument count errors.
	if _, err := db.Query("SELECT ?"); err == nil {
		t.Error("missing argument should fail")
	}
	if _, err := db.Query("SELECT 1", 1); err == nil {
		t.Error("extra argument should fail")
	}
	// A statement inside a transaction uses the same path.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query("SELECT count(*) FROM t WHERE a<?", 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "9" {
		t.Errorf("tx query: %q", got)
	}
	tx.Rollback()
}

// TestParamsDML covers placeholders in INSERT, UPDATE and DELETE.
func TestParamsDML(t *testing.T) {
	ourPath := filepath.Join(t.TempDir(), "ours.db")
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := `CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER);
INSERT INTO t VALUES(1,'one',10),(2,'two',20),(3,'three',30);
CREATE TABLE u(k TEXT UNIQUE, v INTEGER);
`
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	oraPath := filepath.Join(t.TempDir(), "oracle.db")
	runSQLite(t, oraPath, setup)

	steps := []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO t VALUES(?,?,?)", []any{4, "four", 40}},
		{"INSERT INTO t(a,b) VALUES(?,?),(?,?)", []any{5, "five", 6, "six"}},
		{"INSERT INTO t(a,b,c) VALUES(?,?,?)", []any{7, "seven", 70}},
		{"INSERT OR IGNORE INTO t VALUES(?,?,?)", []any{7, "dup", 0}},
		{"INSERT INTO t VALUES(?,?,?)", []any{8, "eight", 80}},
		{"INSERT INTO u VALUES(?,?)", []any{"k1", 1}},
		{"INSERT OR IGNORE INTO u VALUES(?,?)", []any{"k1", 99}},
		{"UPDATE t SET b=? WHERE a=?", []any{"ONE", 1}},
		{"UPDATE t SET b=?, c=? WHERE a IN (?,?)", []any{"x", 0, 5, 6}},
		{"UPDATE OR IGNORE t SET b=? WHERE a=?", []any{"k1", 1}},
		{"DELETE FROM t WHERE a=?", []any{8}},
		{"DELETE FROM t WHERE a IN (?,?)", []any{5, 6}},
		{"UPDATE t SET c=c+? WHERE a=?", []any{100, 2}},
	}
	for _, s := range steps {
		if _, err := db.ExecArgs(s.sql, s.args...); err != nil {
			t.Fatalf("%s %v: %v", s.sql, s.args, err)
		}
		// Compare against the oracle through its own binding.
		runBoundSQLite(t, oraPath, s.sql, s.args)
	}
	for _, q := range []string{
		"SELECT a,b,c FROM t ORDER BY a",
		"SELECT k,v FROM u ORDER BY k",
		"SELECT count(*) FROM t",
	} {
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	// Wrong counts are rejected.
	if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?)", 9, "nine"); err == nil {
		t.Error("short INSERT should fail")
	}
	if _, err := db.ExecArgs("UPDATE t SET b=? WHERE a=?", "x"); err == nil {
		t.Error("short UPDATE should fail")
	}
}

// TestParamsReturning keeps RETURNING on the text path.
func TestParamsReturning(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "r.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("INSERT INTO t VALUES(?,?) RETURNING a, b", 1, "one")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1|one" {
		t.Fatalf("returning: %q", got)
	}
	rows, err = db.Query("UPDATE t SET b=? WHERE a=? RETURNING b", "uno", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "uno" {
		t.Fatalf("update returning: %q", got)
	}
	if _, err := db.ExecArgs("UPDATE t SET b=? WHERE a=? RETURNING b", "zwei", 1); err != nil {
		t.Fatalf("exec update returning: %v", err)
	}
}

// runBoundSQLite runs a parameterised statement through the C shell. The shell
// has no parameter binding on the command line, so literals are substituted by
// this engine's own helper, which is enough for the comparison.
func runBoundSQLite(t *testing.T, path, sql string, args []any) {
	t.Helper()
	bound, err := bindArgs(sql, args)
	if err != nil {
		t.Fatal(err)
	}
	runSQLite(t, path, bound+";\n")
}

func TestNamedParams(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	// Named parameters bind positionally by their order of appearance, and a
	// repeated name shares one value.
	if _, err := db.ExecArgs("INSERT INTO t VALUES(:id, :name)", 1, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecArgs("INSERT INTO t VALUES(@id, @name)", 2, "two"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecArgs("INSERT INTO t VALUES($id, $name)", 3, "three"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT b FROM t WHERE a=:id", 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "two" {
		t.Fatalf("named lookup: %q", got)
	}
	// The same name twice takes one argument.
	if _, err := db.ExecArgs("INSERT INTO t VALUES(:id, :name || :name)", 4, "x"); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT b FROM t WHERE a=4")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "xx" {
		t.Fatalf("repeated name: %q", got)
	}
	// Mixed positional and named parameters.
	if _, err := db.ExecArgs("INSERT INTO t VALUES(?, :name)", 5, "five"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecArgs("INSERT INTO t VALUES(:id, ?)", 6, "six"); err != nil {
		t.Fatal(err)
	}
	// Named parameters in UPDATE and DELETE.
	if _, err := db.ExecArgs("UPDATE t SET b=:b WHERE a=:id", "ONE", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecArgs("DELETE FROM t WHERE a=:id", 6); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT a,b FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	want := "1|ONE\n2|two\n3|three\n4|xx\n5|five"
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
		t.Fatalf("table:\n%s\nwant:\n%s", got, want)
	}
	// Wrong counts are still reported.
	if _, err := db.ExecArgs("UPDATE t SET b=:b WHERE a=:id", "x"); err == nil {
		t.Fatal("missing named argument should fail")
	}
	if _, err := db.ExecArgs("SELECT :a", 1, 2); err == nil {
		t.Fatal("extra argument should fail")
	}
}

func TestDriverNamedParams(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dn.db")
	raw, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Exec("INSERT INTO t VALUES(:a, :b)", sql.Named("a", 1), sql.Named("b", "one"))
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("affected %d", n)
	}
	var b string
	if err := db.QueryRow("SELECT b FROM t WHERE a = :a", sql.Named("a", 1)).Scan(&b); err != nil {
		t.Fatal(err)
	}
	if b != "one" {
		t.Fatalf("b = %q", b)
	}
	// A parameter that is not supplied reads as NULL.
	var v sql.NullString
	var other sql.NullString
	if err := db.QueryRow("SELECT :x, :y", sql.Named("y", "why")).Scan(&v, &other); err != nil {
		t.Fatal(err)
	}
	if v.Valid {
		t.Fatalf("unbound named parameter = %v", v)
	}
	if !other.Valid || other.String != "why" {
		t.Fatalf("bound named parameter = %v", other)
	}
}

// TestNamedPrepared checks that Prepare accepts named parameters and that a
// prepared statement binds them per execution.
func TestNamedPrepared(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "np.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	st, err := db.Prepare("INSERT INTO t VALUES(:a, :b)")
	if err != nil {
		t.Fatal(err)
	}
	for i, b := range []string{"one", "two", "three"} {
		if _, err := st.Exec(i+1, b); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	sel, err := db.Prepare("SELECT b FROM t WHERE a=:a")
	if err != nil {
		t.Fatal(err)
	}
	defer sel.Close()
	rows, err := sel.Query(2)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "two" {
		t.Fatalf("prepared named: %q", got)
	}
	// A named parameter inside a subquery keeps the text path and binds.
	rows, err = db.Query("SELECT count(*) FROM t WHERE a IN (SELECT :a UNION SELECT :b)", 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("named subquery: %q", got)
	}
}

// A prepared statement executed on the database while a SQL transaction is open
// used to pass its argument slice as one argument.
func TestArgsInsideSQLTransaction(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "a.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"); err != nil {
		t.Fatal(err)
	}
	st, err := db.Prepare("INSERT INTO t VALUES(NULL,?,?)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Exec("one", 1.5); err != nil {
		t.Fatalf("prepared inside sql transaction: %v", err)
	}
	if _, err := db.ExecArgs("INSERT INTO t VALUES(NULL,?,?)", "two", 2.5); err != nil {
		t.Fatalf("ExecArgs inside sql transaction: %v", err)
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT b FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "one\ntwo" {
		t.Fatalf("rows: %q", got)
	}
}
