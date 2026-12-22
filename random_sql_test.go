package sqlite

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A deterministic generator keeps a seed meaningful: the same seed produces
// the same statements on every Go version.
type sqlRand struct{ s uint64 }

func (r *sqlRand) next() uint64 {
	r.s = r.s*6364136223846793005 + 1442695040888963407
	return r.s >> 33
}

func (r *sqlRand) intn(n int) int { return int(r.next() % uint64(n)) }

func (r *sqlRand) pick(xs ...string) string { return xs[r.intn(len(xs))] }

func randomSQLQuery(r *sqlRand) string {
	intCols := []string{"a", "b", "c", "d"}
	textCols := []string{"s", "t"}
	expr := func() string {
		switch r.intn(6) {
		case 0:
			return r.pick(intCols...)
		case 1:
			return fmt.Sprintf("%s + %d", r.pick(intCols...), r.intn(10)-5)
		case 2:
			return fmt.Sprintf("abs(%s - %d)", r.pick(intCols...), r.intn(10))
		case 3:
			return fmt.Sprintf("length(%s)", r.pick(textCols...))
		}
		return fmt.Sprintf("coalesce(%s, 0)", r.pick(intCols...))
	}
	cond := func() string {
		if r.intn(2) == 0 {
			c := intCols[r.intn(len(intCols))]
			switch r.intn(6) {
			case 0:
				return fmt.Sprintf("%s = %d", c, r.intn(10))
			case 1:
				return fmt.Sprintf("%s > %d", c, r.intn(10))
			case 2:
				return fmt.Sprintf("%s <= %d", c, r.intn(10))
			case 3:
				return fmt.Sprintf("%s IN (%d,%d,%d)", c, r.intn(5), r.intn(5), r.intn(5))
			}
			return fmt.Sprintf("%s BETWEEN %d AND %d", c, r.intn(5), r.intn(5)+4)
		}
		c := textCols[r.intn(len(textCols))]
		switch r.intn(3) {
		case 0:
			return fmt.Sprintf("%s = '%s'", c, r.pick("x", "y", "z"))
		case 1:
			return fmt.Sprintf("%s IS NULL", c)
		}
		return fmt.Sprintf("%s IS NOT NULL", c)
	}
	var q strings.Builder
	q.WriteString("SELECT ")
	// The shape decides the projection, so a grouped or aggregate query only
	// reads group keys and aggregates (a bare column is arbitrary in SQLite).
	order := " ORDER BY rowid"
	switch r.intn(7) {
	case 0:
		q.WriteString(expr() + ", " + expr())
	case 1:
		col := r.pick(intCols...)
		q.WriteString("DISTINCT " + col)
		order = " ORDER BY 1"
	case 2:
		// One group over the whole table, aggregates only.
		q.WriteString(fmt.Sprintf("count(*), sum(%s), min(%s), max(%s)", r.pick(intCols...), r.pick(intCols...), r.pick(intCols...)))
	case 3:
		// A join whose ordering is fixed by the target rowid and the key.
		q.WriteString("t.a, u.k, u.v FROM t JOIN u ON u.aid = t.a")
		if r.intn(2) == 0 {
			q.WriteString(" WHERE " + cond() + " AND u.v > " + fmt.Sprint(r.intn(5)))
		}
		order = " ORDER BY t.a, u.k"
		break
	case 6:
		// A subquery filter, a compound set or a CASE expression.
		switch r.intn(3) {
		case 0:
			q.WriteString(r.pick(intCols...) + " FROM t WHERE " + r.pick(intCols...) + " IN (SELECT " + r.pick(intCols...) + " FROM t WHERE " + cond() + ")")
			order = " ORDER BY 1"
		case 1:
			q.WriteString("a FROM t WHERE " + cond() + " UNION SELECT a FROM t WHERE " + cond())
			order = " ORDER BY 1"
		default:
			q.WriteString("CASE WHEN " + cond() + " THEN " + r.pick(intCols...) + " ELSE " + r.pick(intCols...) + " END, " + r.pick(intCols...))
			q.WriteString(" FROM t")
			order = " ORDER BY 2"
		}
		break
	case 5:
		// A group per key with an aggregate, and a HAVING filter over it.
		col := r.pick(intCols...)
		q.WriteString(fmt.Sprintf("%s, count(*), sum(%s)", col, r.pick(intCols...)))
		q.WriteString(" FROM t")
		if r.intn(2) == 0 {
			q.WriteString(" WHERE " + cond())
		}
		q.WriteString(" GROUP BY " + col)
		if r.intn(2) == 0 {
			q.WriteString(fmt.Sprintf(" HAVING count(*) > %d", r.intn(4)))
		}
		order = " ORDER BY 1"
		break
	case 4:
		// A window over a fixed ordering.
		q.WriteString("a, b, row_number() OVER (PARTITION BY b ORDER BY a), count(*) OVER (PARTITION BY b)")
		q.WriteString(" FROM t")
		if r.intn(2) == 0 {
			q.WriteString(" WHERE " + cond())
		}
		order = " ORDER BY a"
		break
	}
	if !strings.Contains(q.String(), " FROM t") {
		q.WriteString(" FROM t")
		if r.intn(2) == 0 {
			q.WriteString(" WHERE " + cond() + " AND " + cond())
		}
	}
	switch r.intn(3) {
	case 0:
		order += " DESC"
	case 1:
		order += " NULLS LAST"
	}
	q.WriteString(order)
	if r.intn(4) == 0 {
		q.WriteString(fmt.Sprintf(" LIMIT %d", r.intn(6)))
		if r.intn(3) == 0 {
			q.WriteString(fmt.Sprintf(" OFFSET %d", r.intn(3)))
		}
	}
	return q.String()
}

func randomSQLSchema(t *testing.T) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rnd.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	t.Cleanup(func() { db.Close() })
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b INT, c INT, d INT, s TEXT, t TEXT)")
	mustExecT(t, db, "CREATE INDEX rb ON t(b)")
	mustExecT(t, db, "CREATE INDEX rc ON t(c)")
	mustExecT(t, db, "CREATE INDEX rs ON t(s)")
	mustExecT(t, db, "CREATE TABLE u(k INTEGER PRIMARY KEY, aid INT, v INT)")
	mustExecT(t, db, "CREATE INDEX ua ON u(aid)")
	r := &sqlRand{s: 11}
	for i := 0; i < 60; i++ {
		var b, c, d, s, tv string
		if r.intn(6) == 0 {
			b = "NULL"
		} else {
			b = fmt.Sprint(r.intn(10))
		}
		if r.intn(6) == 0 {
			c = "NULL"
		} else {
			c = fmt.Sprint(r.intn(10))
		}
		d = fmt.Sprint(r.intn(20) - 5)
		if r.intn(5) == 0 {
			s = "NULL"
		} else {
			s = fmt.Sprintf("'%s'", r.pick("alpha", "beta", "gamma", "delta"))
		}
		tv = fmt.Sprintf("'%s'", r.pick("x", "y", "z", "w"))
		mustExecT(t, db, fmt.Sprintf("INSERT INTO t VALUES(%d,%s,%s,%s,%s,%s)", i+1, b, c, d, s, tv))
	}
	for i := 0; i < 90; i++ {
		mustExecT(t, db, fmt.Sprintf("INSERT INTO u VALUES(%d,%d,%d)", i+1, r.intn(70), r.intn(10)))
	}
	return db, path
}

func runRandomSQL(t *testing.T, db *DB, path string, seed uint64, n int) {
	r := &sqlRand{s: seed}
	for i := 0; i < n; i++ {
		q := randomSQLQuery(r)
		want, errC := runSQLiteOrError(t, path, q+";")
		got, errG := queryOrError(db, q)
		if errC != "" || errG != "" {
			if errC != errG {
				t.Fatalf("seed %d query %d:\n%s\nC says %q, ours %q", seed, i, q, errC, errG)
			}
			continue
		}
		if got != want {
			t.Fatalf("seed %d query %d:\n%s\ngot:\n%s\nwant:\n%s", seed, i, q, got, want)
		}
	}
}

func runSQLiteOrError(t *testing.T, path, sql string) (string, string) {
	t.Helper()
	cmd := exec.Command(sqliteCLI(t), "-batch", "-noheader", path)
	cmd.Stdin = strings.NewReader(sql)
	out, err := cmd.CombinedOutput()
	_ = prepareDBFile(path)
	if err != nil {
		return "", "error"
	}
	return strings.TrimSpace(string(out)), ""
}

func queryOrError(db *DB, q string) (string, string) {
	rows, err := db.Query(q)
	if err != nil {
		return "", "error"
	}
	text := strings.TrimSpace(rowsText(collectNoFail(rows)))
	return text, ""
}

func collectNoFail(rows *Rows) [][]Value {
	var out [][]Value
	for rows.Next() {
		out = append(out, append([]Value(nil), rows.Values()...))
	}
	rows.Close()
	return out
}

// TestRandomSQLDifferential compares generated SELECT statements with the C
// shell. It runs a few seeds by default; `go test -run TestRandomSQLDifferential`
// with a larger count hunts for divergences.
func TestRandomSQLDifferential(t *testing.T) {
	t.Parallel()
	db, path := randomSQLSchema(t)
	seeds, queries := 4, 60
	if v := os.Getenv("RANDOM_SEEDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			seeds = n
			queries = 60
		}
	}
	for seed := uint64(1); seed <= uint64(seeds); seed++ {
		runRandomSQL(t, db, path, seed, queries)
	}
}
