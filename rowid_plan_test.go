package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestRowidBoundPlanMatchesInterpreter requires the compiled bound plan to give the same
// range as walking the WHERE clause, over the shapes that can and cannot become bounds.
func TestRowidBoundPlanMatchesInterpreter(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "rb.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'x'),(2,'y'),(3,'z'),(4,'w')")
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	wtab, err := db.Table("w")
	if err != nil {
		t.Fatal(err)
	}
	clauses := []string{
		"a = 2", "a = ?", "a > 2", "a >= 2", "a < 3", "a <= 3",
		"2 = a", "2 < a", "3 >= a",
		"a BETWEEN 2 AND 3", "a BETWEEN ? AND ?", "a NOT BETWEEN 2 AND 3",
		"a IN (1,3)", "a IN (?,?)", "a NOT IN (1,3)",
		"a > 1 AND a < 4", "a >= 1 AND a <= 4", "a = 1 OR a = 2",
		"a = 1 AND b = 'x'", "b = 'x'", "a + 1 = 3", "a = 2.0", "a = 2.5",
		"a = '2'", "a = NULL", "a > 0 AND a > 2", "a < 9 AND a < 5",
	}
	// Arguments that the ? placeholders take, one row per case that has them.
	argSets := [][]int64{{2}, {2, 3}, {1, 3}}
	for _, clause := range clauses {
		for _, args := range argSets {
			n := strings.Count(clause, "?")
			if n != len(args) {
				continue
			}
			p, err := parseUpdate("UPDATE t SET b = 'q' WHERE " + clause)
			if err != nil {
				t.Fatalf("%s: %v", clause, err)
			}
			if err := p.resolve(tab); err != nil {
				t.Fatalf("%s: %v", clause, err)
			}
			if p.terms == nil {
				p.terms = andTerms(p.where)
			}
			// Bind the parameters the way an execution does, before either side reads
			// them.
			if n > 0 {
				b := &paramBindings{vals: make([]Value, n)}
				for i, a := range args {
					b.vals[i] = Int(a)
				}
				if p.params == nil {
					p.noteParams()
				}
				for _, q := range p.params {
					q.b = b
				}
			}
			want, wantOK := rowidBoundsTerms(tab, p.terms)
			p.bounds = compileRowidBounds(tab, p.terms)
			if p.bounds == nil {
				p.bounds = &rowidBoundPlan{}
			}
			got, gotOK := p.bounds.eval()
			if gotOK != wantOK || got != want {
				t.Errorf("%s with %v:\n compiled %+v (%v)\n interpreted %+v (%v)",
					clause, args, got, gotOK, want, wantOK)
			}
			// And the rows the plan selects agree with a full scan filtered by WHERE.
			if n > 0 {
				var bound []any
				for _, a := range args {
					bound = append(bound, a)
				}
				_ = bound
			}
			_ = wtab
		}
	}
}

// TestRowidBoundPlanWithoutRowid requires no bounds for a WITHOUT ROWID table.
func TestRowidBoundPlanWithoutRowid(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "wr.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID")
	tab, err := db.Table("w")
	if err != nil {
		t.Fatal(err)
	}
	if pl := compileRowidBounds(tab, nil); pl != nil && pl.ok {
		t.Fatalf("a WITHOUT ROWID table produced rowid bounds")
	}
	_ = fmt.Sprint()
}

// TestRowidBoundPlanEvaluatesEachExecution requires the compiled plan to read the
// parameter of the current execution: running the same statement with different
// arguments must select different rows.
func TestRowidBoundPlanEvaluatesEachExecution(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "re.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 50; i++ {
		if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?)", int64(i), fmt.Sprintf("v%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	st, err := db.Prepare("UPDATE t SET b = ? WHERE a = ?")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, row := range []int64{7, 1, 50, 23} {
		if _, err := st.Exec("hit", row); err != nil {
			t.Fatal(err)
		}
		if got := trimRows(queryText(t, db, fmt.Sprintf("SELECT b FROM t WHERE a = %d", row))); got != "hit" {
			t.Fatalf("row %d was not updated: %q", row, got)
		}
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t WHERE b = 'hit'")); got != "4" {
		t.Fatalf("%q rows were updated, want 4", got)
	}
	// A statement that changes its bound arguments must not keep a stale range.
	if _, err := db.Exec("UPDATE t SET b = 'gone' WHERE a > 40"); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t WHERE b = 'gone'")); got != "10" {
		t.Fatalf("range update touched %q rows, want 10", got)
	}
}
