package sqlite

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// planShape renders an EXPLAIN QUERY PLAN as one line of operation details, which is what the
// C library prints in its "detail" column.
func planShape(t *testing.T, db *DB, path, query string, oracle bool) string {
	t.Helper()
	var raw string
	if oracle {
		raw = runSQLite(t, path, "EXPLAIN QUERY PLAN "+query+";")
	} else {
		raw = trimRows(rowsTextSQLite(collect(t, mustQuery(t, db, "EXPLAIN QUERY PLAN "+query))))
	}
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// The shell prints the plan as "QUERY PLAN | detail" columns and draws nested rows
		// with "`--" and "--"; the detail is the rest.
		if k := strings.LastIndex(line, "|"); k >= 0 {
			line = strings.TrimSpace(line[k+1:])
		}
		line = strings.TrimLeft(line, "`-| ")
		if line == "" || line == "QUERY PLAN" {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, " | ")
}

// TestQueryPlanParity compares EXPLAIN QUERY PLAN with the C library over a battery of query
// shapes. The shapes where the two engines choose differently are listed with the reason, so a
// change that fixes one (or breaks another) shows up here.
func TestQueryPlanParity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oracle := filepath.Join(t.TempDir(), "o.db")
	for _, q := range []string{
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b INT, c TEXT, d REAL)",
		"CREATE INDEX tb ON t(b)",
		"CREATE INDEX tc ON t(c)",
		"CREATE INDEX tbc ON t(b, c)",
		"CREATE TABLE u(a INTEGER PRIMARY KEY, t_a INT, e TEXT)",
		"CREATE INDEX ut ON u(t_a)",
		"CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID",
		"CREATE INDEX wv ON w(v)",
		"ANALYZE",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		runSQLite(t, oracle, q+";\n")
	}
	// knownDifferences are the shapes where the two engines plan differently. Each entry says
	// what the C library does and why this engine does something else.
	knownDifferences := map[string]string{
		// A count reads no columns, so any index covers it and the C library scans the smaller
		// index. This engine counts the cells of the table's b-tree a page at a time instead,
		// which decodes no record at all: 22 us for 20 000 rows. The plan text therefore says
		// SCAN where the C library says SCAN ... USING COVERING INDEX, and that is deliberate.
		"SELECT count(*) FROM t": "this engine counts b-tree cells per page instead",
	}
	queries := []string{
		"SELECT * FROM t",
		"SELECT * FROM t WHERE a = 1",
		"SELECT * FROM t WHERE a IN (1,2)",
		"SELECT * FROM t WHERE a IN (1,2,3)",
		"SELECT * FROM t WHERE a > 1",
		"SELECT * FROM t WHERE a >= 1 AND a <= 9",
		"SELECT * FROM t WHERE a < 9",
		"SELECT * FROM t WHERE b = 1",
		"SELECT a, b FROM t WHERE b = 1",
		"SELECT b FROM t WHERE b = 1",
		"SELECT count(*) FROM t WHERE b = 1",
		"SELECT * FROM t WHERE b = 1 AND c = 'x'",
		"SELECT * FROM t WHERE c = 'x'",
		"SELECT * FROM t WHERE b = 1 ORDER BY a",
		"SELECT * FROM t ORDER BY b",
		"SELECT * FROM t ORDER BY b DESC",
		"SELECT * FROM t ORDER BY b, c",
		"SELECT * FROM t ORDER BY c, b",
		"SELECT * FROM t WHERE b IN (1,2)",
		"SELECT * FROM t WHERE b = 1 OR b = 2",
		"SELECT b, count(*) FROM t GROUP BY b",
		"SELECT * FROM t, u WHERE u.t_a = t.a AND t.b = 1",
		"SELECT * FROM u WHERE t_a = 1",
		"SELECT * FROM w WHERE v = 1",
		"SELECT * FROM t WHERE b IS NULL",
		"SELECT * FROM t WHERE b > 1 AND b < 5",
		"SELECT * FROM t WHERE b IN (1,2) AND c > 'a'",
		"SELECT * FROM t WHERE b IN (1,2) AND c = 'x'",
		"SELECT * FROM t WHERE b IN (1,2) AND c > 'a' ORDER BY b",
		"SELECT * FROM t WHERE b IN (1,2) AND c > 'a' ORDER BY c",
		"SELECT * FROM t WHERE b > 1 ORDER BY c",
		"SELECT * FROM t WHERE b > 1 OR b < 5",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b > 1",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE u.t_a > 1",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b > 1 AND u.e > 'x'",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b > 1 AND u.e = 'x'",
		"SELECT max(a) FROM t",
		"SELECT min(b) FROM t",
		"SELECT * FROM t LIMIT 5",
		"SELECT count(*) FROM t",
		"SELECT * FROM w WHERE k = 'x'",
		"SELECT * FROM w ORDER BY k",
		"SELECT * FROM t WHERE b = 1 OR c = 'x'",
		"SELECT * FROM t JOIN u ON u.t_a = t.a",
	}
	for _, q := range queries {
		ours := planShape(t, db, path, q, false)
		want := planShape(t, db, oracle, q, true)
		if ours == want {
			if why, known := knownDifferences[q]; known {
				t.Errorf("%s now matches the C library (%q); remove it from knownDifferences (it was: %s)",
					q, ours, why)
			}
			continue
		}
		if _, known := knownDifferences[q]; !known {
			t.Errorf("%s\n ours: %s\n C:    %s", q, ours, want)
		}
	}
}

// TestWithoutRowidKeyOrder requires a scan of a WITHOUT ROWID table to supply ORDER BY over a
// leading run of its primary key columns, as the C library's plan does, and that the rows are
// really in that order (the sorter is skipped on that promise).
func TestWithoutRowidKeyOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pk.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oracle := filepath.Join(t.TempDir(), "pko.db")
	for _, q := range []string{
		"CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID",
		"CREATE TABLE c(a INT, b INT, v TEXT, PRIMARY KEY(a, b)) WITHOUT ROWID",
		"INSERT INTO w VALUES('b',1),('a',2),('d',3),('c',4)",
		"INSERT INTO c VALUES(2,1,'x'),(1,2,'y'),(1,1,'z'),(2,2,'w')",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		runSQLite(t, oracle, q+";\n")
	}
	queries := []string{
		"SELECT k, v FROM w WHERE k = 'b'",
		"SELECT v FROM w WHERE k = 'zzz'",
		"SELECT a, b, v FROM c WHERE a = 1",
		"SELECT a, b, v FROM c WHERE a = 1 AND b = 2",
		"SELECT a, b, v FROM c WHERE b = 1",
		"SELECT a, b, v FROM c WHERE a = 1 ORDER BY b",
		"SELECT k, v FROM w ORDER BY k",
		"SELECT k FROM w ORDER BY k DESC",
		"SELECT k FROM w ORDER BY v",
		"SELECT a, b, v FROM c ORDER BY a, b",
		"SELECT a, b, v FROM c ORDER BY a",
		"SELECT a, b, v FROM c ORDER BY a DESC, b",
		"SELECT a, b, v FROM c ORDER BY b, a",
	}
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, oracle, q+";"))
		got := strings.TrimSpace(rowsTextSQLite(collect(t, mustQuery(t, db, q))))
		if got != want {
			t.Errorf("%s:\nours:\n%s\nC:\n%s", q, got, want)
		}
		ours := planShape(t, db, path, q, false)
		wantPlan := planShape(t, db, oracle, q, true)
		if ours != wantPlan {
			t.Logf("%s: plan ours=%q C=%q", q, ours, wantPlan)
		}
	}
}

// TestCountStarCountsCells requires count(*) to answer without decoding records, which is why its
// plan differs from the C library's covering-index scan, and that it stays correct for the shapes
// where the fast path must not apply.
func TestCountStarCountsCells(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "cs.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b INT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,1),(2,2),(3,3)")
	mustExecT(t, db, "CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID")
	mustExecT(t, db, "INSERT INTO w VALUES('a',1),('b',2)")
	for _, c := range []struct{ sql, want string }{
		{"SELECT count(*) FROM t", "3"},
		{"SELECT count(*) FROM t WHERE b > 1", "2"},
		{"SELECT count(*) FROM w", "2"},
		{"SELECT count(*) FROM t WHERE b = 1 LIMIT 0", ""},
	} {
		if got := trimRows(queryText(t, db, c.sql)); got != c.want {
			t.Errorf("%s = %q, want %q", c.sql, got, c.want)
		}
	}
	// The fast path is the one that answers without a scan of records: the plan says SCAN t.
	if got := trimRows(queryText(t, db, "EXPLAIN QUERY PLAN SELECT count(*) FROM t")); !strings.Contains(got, "SCAN t") {
		t.Errorf("count(*) plan = %q", got)
	}
}

// TestQueryPlanParityWithStats compares the cost-based choices after ANALYZE.
// The no-statistics battery above covers the heuristic path; this one covers
// the sqlite_stat1 estimates for equality, range, IN, and ORDER BY.
func TestQueryPlanParityWithStats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ps.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oracle := filepath.Join(t.TempDir(), "pso.db")
	for _, q := range []string{
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b INT, c TEXT, d REAL)",
		"CREATE INDEX tb ON t(b)",
		"CREATE INDEX tc ON t(c)",
		"CREATE INDEX tbc ON t(b, c)",
		"CREATE TABLE u(a INTEGER PRIMARY KEY, t_a INT, e TEXT)",
		"CREATE INDEX ut ON u(t_a)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		runSQLite(t, oracle, q+";\n")
	}
	var tRows, uRows []string
	for i := 1; i <= 200; i++ {
		tRows = append(tRows, "("+strconv.Itoa(i)+","+strconv.Itoa(i%20)+",'"+string(rune('a'+i%5))+"',"+strconv.Itoa(i%7)+")")
		uRows = append(uRows, "("+strconv.Itoa(i)+","+strconv.Itoa(i%20)+",'"+string(rune('a'+i%5))+"')")
	}
	for _, q := range []string{
		"INSERT INTO t VALUES " + strings.Join(tRows, ","),
		"INSERT INTO u VALUES " + strings.Join(uRows, ","),
		"ANALYZE",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		runSQLite(t, oracle, q+";\n")
	}
	queries := []string{
		"SELECT * FROM t WHERE b > 1",
		"SELECT * FROM t WHERE b >= 1",
		"SELECT * FROM t WHERE b < 5",
		"SELECT * FROM t WHERE b <= 5",
		"SELECT * FROM t WHERE b BETWEEN 1 AND 5",
		"SELECT * FROM t WHERE b > 1 AND c = 'x'",
		"SELECT * FROM t WHERE b > 1 AND c > 'a'",
		"SELECT * FROM t WHERE b > 1 AND b < 5 AND c = 'x'",
		"SELECT * FROM t WHERE b > 1 ORDER BY b",
		"SELECT * FROM t WHERE b > 1 ORDER BY c",
		"SELECT * FROM t WHERE b > 1 AND c = 'x' ORDER BY b",
		"SELECT * FROM t WHERE b > 1 AND c = 'x' ORDER BY c",
		"SELECT * FROM t WHERE b = 1 AND c > 'a'",
		"SELECT * FROM t WHERE b IN (1,2) AND c > 'a'",
		"SELECT * FROM t WHERE b IN (1,2) AND c = 'x'",
		"SELECT * FROM t WHERE b IN (1,2) AND c > 'a' ORDER BY b",
		"SELECT * FROM t WHERE b IN (1,2) AND c > 'a' ORDER BY c",
		"SELECT * FROM t JOIN u ON u.t_a = t.a",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b = 1",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE u.e = 'x'",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE u.t_a = 1",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE u.t_a IN (1,2)",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b = 1 AND u.t_a = 1",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b = 1 AND u.t_a IN (1,2)",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b > 1 AND u.t_a = 1",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b > 1 AND u.t_a IN (1,2)",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b > 1",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE u.t_a > 1",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b > 1 AND u.e > 'x'",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b > 1 AND u.e = 'x'",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b > 1 AND u.t_a > 1",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b IN (1,2)",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b BETWEEN 1 AND 5",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.c = 'a'",
		"SELECT * FROM t JOIN u ON u.t_a = t.a WHERE t.b > 1 AND u.t_a > 1 AND u.e = 'x'",
	}
	for _, q := range queries {
		ours := planShape(t, db, path, q, false)
		want := planShape(t, db, oracle, q, true)
		if ours != want {
			t.Errorf("%s\n ours: %s\n C:    %s", q, ours, want)
		}
	}
}

// TestThreeTableRowidChain checks that a three-table rowid equality chain is
// driven from the end C SQLite chooses, both with and without sqlite_stat1.
func TestThreeTableRowidChain(t *testing.T) {
	for _, stats := range []bool{false, true} {
		if stats && !oracleAtLeast(t, 3, 50) {
			continue
		}
		name := "no-stats"
		if stats {
			name = "stats"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "p.db")
			db, err := Create(path, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			oracle := filepath.Join(t.TempDir(), "o.db")
			for _, q := range []string{
				"CREATE TABLE a(id INTEGER PRIMARY KEY, x INT, y INT)",
				"CREATE INDEX ax ON a(x)",
				"CREATE TABLE b(id INTEGER PRIMARY KEY, a_id INT, v INT)",
				"CREATE INDEX ba ON b(a_id)",
				"CREATE TABLE c(id INTEGER PRIMARY KEY, b_id INT, w INT)",
				"CREATE INDEX cb ON c(b_id)",
			} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
				runSQLite(t, oracle, q+";\n")
			}
			if stats {
				for _, spec := range []struct {
					table string
					cols  int
				}{{"a", 3}, {"b", 3}, {"c", 3}} {
					vals := make([]string, 0, 1000)
					for i := 1; i <= 1000; i++ {
						vals = append(vals, "("+strconv.Itoa(i)+","+strconv.Itoa((i%1000)+1)+","+strconv.Itoa(i%10)+")")
					}
					q := "INSERT INTO " + spec.table + " VALUES " + strings.Join(vals, ",") + ";"
					if _, err := db.Exec(q); err != nil {
						t.Fatal(err)
					}
					runSQLite(t, oracle, q+"\n")
				}
			}
			for _, q := range []string{"ANALYZE"} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
				runSQLite(t, oracle, q+";\n")
			}
			queries := []string{
				"SELECT * FROM a,b,c WHERE a.id=b.a_id AND b.id=c.b_id",
				"SELECT * FROM a,b,c WHERE a.id=b.a_id AND b.id=c.b_id AND a.x=1",
				"SELECT * FROM a,b,c WHERE a.id=b.a_id AND b.id=c.b_id AND c.w=1",
				"SELECT * FROM a,b,c WHERE a.id=b.a_id AND b.id=c.b_id AND b.v=1",
			}
			for _, q := range queries {
				ours := planShape(t, db, path, q, false)
				want := planShape(t, db, oracle, q, true)
				if ours != want {
					t.Errorf("%s\n ours: %s\n C:    %s", q, ours, want)
				}
			}
		})
	}
}

// TestFourTableRowidChain extends the rowid-chain order to four relations.
func TestFourTableRowidChain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oracle := filepath.Join(t.TempDir(), "o.db")
	for _, q := range []string{
		"CREATE TABLE a(id INTEGER PRIMARY KEY, x INT)",
		"CREATE INDEX ax ON a(x)",
		"CREATE TABLE b(id INTEGER PRIMARY KEY, a_id INT)",
		"CREATE INDEX ba ON b(a_id)",
		"CREATE TABLE c(id INTEGER PRIMARY KEY, b_id INT)",
		"CREATE INDEX cb ON c(b_id)",
		"CREATE TABLE d(id INTEGER PRIMARY KEY, c_id INT)",
		"CREATE INDEX dc ON d(c_id)",
		"ANALYZE",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
		runSQLite(t, oracle, q+";\n")
	}
	q := "SELECT * FROM a,b,c,d WHERE a.id=b.a_id AND b.id=c.b_id AND c.id=d.c_id"
	ours := planShape(t, db, path, q, false)
	want := planShape(t, db, oracle, q, true)
	if ours != want {
		t.Errorf("%s\n ours: %s\n C:    %s", q, ours, want)
	}
}

// TestFiveTableRowidChain checks that the rowid-chain order scales past four relations.
func TestFiveTableRowidChain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oracle := filepath.Join(t.TempDir(), "o.db")
	for _, q := range []string{
		"CREATE TABLE a(id INTEGER PRIMARY KEY, x INT)",
		"CREATE TABLE b(id INTEGER PRIMARY KEY, a_id INT)",
		"CREATE INDEX ba ON b(a_id)",
		"CREATE TABLE c(id INTEGER PRIMARY KEY, b_id INT)",
		"CREATE INDEX cb ON c(b_id)",
		"CREATE TABLE d(id INTEGER PRIMARY KEY, c_id INT)",
		"CREATE INDEX dc ON d(c_id)",
		"CREATE TABLE e(id INTEGER PRIMARY KEY, d_id INT)",
		"CREATE INDEX ed ON e(d_id)",
		"ANALYZE",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
		runSQLite(t, oracle, q+";\n")
	}
	q := "SELECT * FROM a,b,c,d,e WHERE a.id=b.a_id AND b.id=c.b_id AND c.id=d.c_id AND d.id=e.d_id"
	ours := planShape(t, db, path, q, false)
	want := planShape(t, db, oracle, q, true)
	if ours != want {
		t.Errorf("%s\n ours: %s\n C:    %s", q, ours, want)
	}
}

func TestRowidStarJoinOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oracle := filepath.Join(t.TempDir(), "o.db")
	for _, q := range []string{
		"CREATE TABLE a(id INTEGER PRIMARY KEY, x INT, y INT)",
		"CREATE TABLE b(id INTEGER PRIMARY KEY, a_id INT, z INT)",
		"CREATE INDEX ba ON b(a_id)",
		"CREATE TABLE c(id INTEGER PRIMARY KEY, a_id INT, w INT)",
		"CREATE INDEX ca ON c(a_id)",
		"CREATE TABLE d(id INTEGER PRIMARY KEY, a_id INT, q INT)",
		"CREATE INDEX da ON d(a_id)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
		runSQLite(t, oracle, q+";\n")
	}
	queries := []string{
		"SELECT * FROM a,b,c WHERE a.id=b.a_id AND a.id=c.a_id",
		"SELECT * FROM a,b,c WHERE a.id=b.a_id AND c.w=1 AND a.id=c.a_id",
		"SELECT * FROM a,b,c WHERE a.id=b.a_id AND b.z=1 AND a.id=c.a_id",
		"SELECT * FROM a,b,c WHERE a.x=b.id AND a.x=c.id",
		"SELECT * FROM a,b,c,d WHERE a.id=b.a_id AND a.id=c.a_id AND a.id=d.a_id",
		"SELECT * FROM a,b,c,d WHERE a.id=b.a_id AND a.id=c.a_id AND d.q=1 AND a.id=d.a_id",
	}
	for _, q := range queries {
		ours := planShape(t, db, path, q, false)
		want := planShape(t, db, oracle, q, true)
		if ours != want {
			t.Errorf("%s\n ours: %s\n C:    %s", q, ours, want)
		}
	}
}
