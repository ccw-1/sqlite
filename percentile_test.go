package sqlite

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
)

func TestPercentileFamily(t *testing.T) {
	if !oracleHasFunction(t, "median(1)") {
		t.Skip("oracle has no percentile family")
	}
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "p.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := "CREATE TABLE t(g INT, y REAL)" +
		"; INSERT INTO t VALUES(1,10),(1,20),(1,30),(1,40),(2,5),(2,NULL),(2,7),(3,1)"
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	ora := filepath.Join(dir, "c.db")
	runSQLite(t, ora, setup)
	for _, q := range []string{
		"SELECT median(y) FROM t",
		"SELECT g, median(y) FROM t GROUP BY g ORDER BY g",
		"SELECT percentile(y, 25), percentile(y, 50), percentile(y, 75), percentile(y, 100), percentile(y, 0) FROM t WHERE g = 1",
		"SELECT percentile_cont(y, 0.5), percentile_disc(y, 0.5) FROM t WHERE g = 1",
		"SELECT percentile_cont(y, 0.3), percentile_disc(y, 0.3) FROM t WHERE g = 1",
		"SELECT percentile_cont(y, 1.0), percentile_disc(y, 1.0), percentile_disc(y, 0.0) FROM t WHERE g = 1",
		"SELECT median(y) OVER (ORDER BY y) FROM t WHERE g = 1",
		"SELECT percentile_cont(y, 1.0) OVER (ORDER BY y) FROM t WHERE g = 1",
		"SELECT percentile(y, '50') FROM t WHERE g = 1",
		"SELECT median(y) FROM t WHERE g = 3",
		"SELECT median(y) FROM t WHERE g = 4",
	} {
		got, gerr := queryTextErr(t, db, q)
		want := strings.TrimSpace(runSQLite(t, ora, q+";"))
		if gerr != nil {
			t.Fatalf("%s: %v", q, gerr)
		}
		if strings.TrimSpace(got) != want {
			t.Errorf("%s:\n got %q\nwant %q", q, strings.TrimSpace(got), want)
		}
	}
	// A fraction that lands between two values interpolates. The exact double can
	// differ from the C library's by one unit in the last place on hosts where the
	// compiler rounds an inline product differently, so compare it numerically.
	v, err := db.Query("SELECT percentile(y, 50.0001) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	got := collect(t, v)
	if len(got) != 1 || got[0][0].Kind != KindFloat || math.Abs(got[0][0].Float-10.00006) > 1e-9 {
		t.Fatalf("percentile(y, 50.0001) = %v, want 10.00006", got)
	}
	// The error paths follow the C library.
	for _, c := range []struct{ sql, want string }{
		{"SELECT percentile(y, 101) FROM t", "not between 0.0 and 100.0"},
		{"SELECT percentile_cont(y, 1.5) FROM t", "not between 0.0 and 1.0"},
		{"SELECT percentile(y, x'35') FROM t", "not between 0.0 and 100.0"},
		{"SELECT percentile(y, CASE WHEN y = 10 THEN 25 ELSE 50 END) FROM t WHERE g = 1", "not the same for all input rows"},
		{"SELECT percentile('abc', 50) FROM t", "not numeric"},
		{"SELECT percentile(1e308 * 10, 50) FROM t", "Inf input"},
		{"SELECT percentile(DISTINCT y) FROM t", ""},
		{"SELECT median(y, 50) FROM t", "wrong number of arguments"},
	} {
		_, err := db.Query(c.sql)
		if c.want == "" {
			if err == nil {
				t.Errorf("%s: expected an error", c.sql)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.sql, err, c.want)
		}
	}
}

func queryTextErr(t *testing.T, db *DB, q string) (string, error) {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		return "", err
	}
	return rowsTextSQLite(collect(t, rows)), nil
}
