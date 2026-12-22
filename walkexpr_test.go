package sqlite

import (
	"path/filepath"
	"testing"
)

// The constructor matrix: every expression node type, built around a sentinel
// column, and every walker must reach that column. Before exprChildren centralised
// the shape of the tree, ten hand written switches each missed at least one type,
// which made walkers silently skip subexpressions.
func TestExprWalkersVisitEveryNodeType(t *testing.T) {
	sentinel := &qcol{table: "t", name: "marker", idx: 7}
	inner := func() qexpr { return sentinel }
	coll := func() *qcollate { return &qcollate{e: inner(), coll: "NOCASE"} }
	// Each constructor puts the sentinel somewhere below itself.
	nodes := map[string]qexpr{
		"qbin":     &qbin{op: "=", left: inner(), right: &qlit{v: Int(1)}},
		"qarith":   &qarith{op: "+", left: inner(), right: &qlit{v: Int(1)}},
		"qbit":     &qbit{op: "|", left: inner(), right: &qlit{v: Int(1)}},
		"qconcat":  &qconcat{left: inner(), right: &qlit{v: Text("x")}},
		"qneg":     &qneg{e: inner()},
		"qnot":     &qnot{e: inner()},
		"qbitnot":  &qbitnot{e: inner()},
		"qcast":    &qcast{e: inner(), typ: castText},
		"qcollate": coll(),
		"qisnull":  &qisnull{e: inner()},
		"qisbool":  &qisbool{e: inner(), want: true},
		"qbetween": &qbetween{left: inner(), lo: &qlit{v: Int(0)}, hi: &qlit{v: Int(2)}},
		"qlike":    &qlike{left: inner(), pattern: &qlit{v: Text("%a%")}},
		"qmatches": &qmatches{left: inner(), pattern: &qlit{v: Text("a")}},
		"qrow":     &qrow{items: []qexpr{inner(), &qlit{v: Int(1)}}},
		"inExpr":   &inExpr{left: inner(), list: []qexpr{&qlit{v: Int(1)}}},
		"qcase":    &qcase{base: inner(), whens: []whenClause{{when: &qlit{v: Int(1)}, then: inner()}}, els: inner()},
		"funcExpr": &funcExpr{name: "length", args: []qexpr{inner()}},
		"aggExpr":  &aggExpr{name: "sum", arg: inner(), filter: inner(), order: []orderTerm{{expr: inner()}}},
		"windowExpr": &windowExpr{name: "sum", args: []qexpr{inner()}, filter: inner(),
			spec: windowSpec{partition: []qexpr{inner()}, order: []orderTerm{{expr: inner()}}}},
		"qparam": nil, // a parameter is not a column; checked separately below.
	}
	for name, e := range nodes {
		if e == nil {
			continue
		}
		// walkColumnExprs must find the sentinel.
		found := 0
		walkColumnExprs(e, func(c *qcol) {
			if c == sentinel {
				found++
			}
		})
		if found == 0 {
			t.Errorf("%s: walkColumnExprs missed the column", name)
		}
		// hasColumnRef must see a column.
		if !hasColumnRef(e) {
			t.Errorf("%s: hasColumnRef missed the column", name)
		}
		// The rewriting walker must reach the sentinel too.
		replaced := false
		clone := cloneExpr(e)
		walkExpr(clone, func(n qexpr) {
			if c, ok := n.(*qcol); ok && c.name == "marker" {
				replaced = true
			}
		})
		if !replaced {
			t.Errorf("%s: cloneExpr lost the column", name)
		}
		// resetColumnIdxs must reset it, which is what a reordered join needs.
		clone = cloneExpr(e)
		resetColumnIdxs(clone)
		reset := true
		walkExpr(clone, func(n qexpr) {
			if c, ok := n.(*qcol); ok && c.name == "marker" && c.idx != -2 {
				reset = false
			}
		})
		if !reset {
			t.Errorf("%s: resetColumnIdxs missed the column", name)
		}
		// applyExprDB must reach every function, aggregate and window node.
		clone = cloneExpr(e)
		applyExprDB(clone, (*DB)(nil))
	}
	// Parameters: numbering and binding must reach a parameter inside every
	// constructor, and aggregates inside them must be collected.
	param := func() qexpr { return &qparam{} }
	argNodes := map[string]qexpr{
		"qbin":     &qbin{op: "=", left: param(), right: &qlit{v: Int(1)}},
		"qconcat":  &qconcat{left: param(), right: &qlit{v: Text("x")}},
		"qbit":     &qbit{op: "|", left: param(), right: &qlit{v: Int(1)}},
		"qcase":    &qcase{base: param(), els: &qlit{v: Int(1)}},
		"qbetween": &qbetween{left: param(), lo: &qlit{v: Int(0)}, hi: &qlit{v: Int(2)}},
		"qlike":    &qlike{left: param(), pattern: &qlit{v: Text("%a%")}},
		"qmatches": &qmatches{left: param(), pattern: &qlit{v: Text("a")}},
		"inExpr":   &inExpr{left: param(), list: []qexpr{&qlit{v: Int(1)}}},
		"qrow":     &qrow{items: []qexpr{param()}},
	}
	for name, e := range argNodes {
		next := 0
		numberParams(e, &next)
		if next == 0 {
			t.Errorf("%s: numberParams missed the parameter", name)
		}
	}
	agg := &aggExpr{name: "count", star: true}
	aggNodes := map[string]qexpr{
		"qconcat":  &qconcat{left: agg, right: &qlit{v: Text("x")}},
		"qbit":     &qbit{op: "|", left: agg, right: &qlit{v: Int(1)}},
		"qbitnot":  &qbitnot{e: agg},
		"qbetween": &qbetween{left: agg, lo: &qlit{v: Int(0)}, hi: &qlit{v: Int(2)}},
		"qlike":    &qlike{left: agg, pattern: &qlit{v: Text("%a%")}},
		"qrow":     &qrow{items: []qexpr{agg}},
	}
	for name, e := range aggNodes {
		var out []*aggExpr
		collectAggs(e, make(map[*aggExpr]bool), &out)
		if len(out) != 1 {
			t.Errorf("%s: collectAggs found %d aggregates, want 1", name, len(out))
		}
		if !exprHasAggregate(e) {
			t.Errorf("%s: exprHasAggregate missed the aggregate", name)
		}
	}
}

// The three results the review found wrong: an aggregate nested in another
// operator, a column expression used as an index bound, and a column left over from
// a reordered join.
func TestWalkedExpressionsMatchSQLite(t *testing.T) {
	dir := t.TempDir()
	ours, err := Create(filepath.Join(dir, "w.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer ours.Close()
	ora := filepath.Join(dir, "c.db")
	setup := "CREATE TABLE t(a INTEGER, b INTEGER, s TEXT); CREATE INDEX ia ON t(a);" +
		"INSERT INTO t VALUES(1,1,'1'),(2,2,'2'),(3,3,'3'),(4,9,'4');"
	if _, err := ours.Exec(setup); err != nil {
		t.Fatal(err)
	}
	runSQLite(t, ora, setup)
	for _, q := range []string{
		"SELECT quote(a) FROM t WHERE a = b|0",
		"SELECT quote(a) FROM t WHERE a = b&15",
		"SELECT quote(a) FROM t WHERE a = b||''",
		"SELECT count(*) FROM t WHERE a = b|0",
		"SELECT count(*) || 'x' FROM t",
		"SELECT sum(a) | 1 FROM t",
		"SELECT sum(a) || 'y' FROM t GROUP BY (a>1)",
		"SELECT b, sum(a) BETWEEN 5 AND 100 FROM t GROUP BY b",
		"SELECT b, sum(a) LIKE '%10%' FROM t GROUP BY b",
		"SELECT CASE WHEN count(*) > 0 THEN 'yes' ELSE 'no' END FROM t GROUP BY b",
	} {
		got := trimRows(queryText(t, ours, q))
		want := trimRows(runSQLite(t, ora, q+";"))
		if got != want {
			t.Errorf("%s:\n got %q\nwant %q", q, got, want)
		}
	}
	// A reordered join must not keep the column indexes of the old order.
	setup2 := "CREATE TABLE big(id INTEGER PRIMARY KEY, n INTEGER, a TEXT);" +
		"CREATE TABLE small(id INTEGER PRIMARY KEY, n INTEGER, y TEXT);"
	ours2, err := Create(filepath.Join(dir, "j.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer ours2.Close()
	ora2 := filepath.Join(dir, "jc.db")
	if _, err := ours2.Exec(setup2); err != nil {
		t.Fatal(err)
	}
	runSQLite(t, ora2, setup2)
	tx, err := ours2.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 1000; i++ {
		if _, err := tx.ExecArgs("INSERT INTO big VALUES(?,?,'B'||?)", i, 5000+i, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = ours2.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 10; i++ {
		if _, err := tx.ExecArgs("INSERT INTO small VALUES(?,?,'S'||?)", i, i, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := ours2.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	runSQLite(t, ora2, "BEGIN; INSERT INTO big SELECT value, 5000+value, 'B'||value FROM generate_series(1,1000);"+
		"INSERT INTO small SELECT value, value, 'S'||value FROM generate_series(1,10); COMMIT; ANALYZE;")
	for _, q := range []string{
		"SELECT big.a || small.y FROM big, small WHERE big.id=small.id ORDER BY big.id LIMIT 3",
		"SELECT quote(~big.n) FROM big, small WHERE big.id=small.id ORDER BY big.id LIMIT 3",
		"SELECT big.id FROM big, small WHERE (big.n, small.n) = (5001, 1)",
	} {
		got := trimRows(queryText(t, ours2, q))
		want := trimRows(runSQLite(t, ora2, q+";"))
		if got != want {
			t.Errorf("%s:\n got %q\nwant %q", q, got, want)
		}
	}
}
