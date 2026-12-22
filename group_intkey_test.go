package sqlite

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestGroupByIntKeyMatchesEncodedKey requires the integer-key group path to produce the same
// groups, counts and aggregates as the encoded string key it replaces, across the shapes
// where grouping is subtle: an integral real joining its integer group, a non-integral real,
// NULL keys, and a collation that must not take the path at all.
func TestGroupByIntKeyMatchesC(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gi.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := []string{
		"CREATE TABLE t(a INTEGER PRIMARY KEY, k INT, r REAL, s TEXT)",
		"INSERT INTO t VALUES(1,1,1.0,'a'),(2,1.0,2.5,'A'),(3,2,3.0,'b'),(4,NULL,4.5,'B'),(5,2,5.0,'a'),(6,3,NULL,'A')",
		"INSERT INTO t VALUES(7,1.5,1.0,'a'),(8,-0.0,0.0,'A')",
	}
	for _, q := range setup {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	oracle := filepath.Join(t.TempDir(), "goracle.db")
	runSQLite(t, oracle, strings.Join(setup, ";\n")+";\n")
	queries := []string{
		"SELECT k, count(*), sum(r) FROM t GROUP BY k ORDER BY k",
		"SELECT CAST(k AS INTEGER), count(*) FROM t GROUP BY 1 ORDER BY 1",
		"SELECT k, group_concat(s) FROM t GROUP BY k ORDER BY k",
		"SELECT s, count(*) FROM t GROUP BY s ORDER BY s",
		"SELECT s, count(*) FROM t GROUP BY s COLLATE NOCASE ORDER BY s COLLATE NOCASE",
		"SELECT k, count(*) FROM t GROUP BY k HAVING count(*) > 1 ORDER BY k",
		"SELECT k, count(*) FROM t GROUP BY k ORDER BY count(*) DESC, k",
		"SELECT count(DISTINCT k), count(*) FROM t",
		"SELECT r, count(*) FROM t GROUP BY r ORDER BY r",
	}
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, oracle, q+";"))
		got := strings.TrimSpace(rowsTextSQLite(collect(t, mustQuery(t, db, q))))
		if got != want {
			t.Errorf("%s:\nours:\n%s\nC:\n%s", q, got, want)
		}
	}
	// A large grouping agrees too, with the rows inserted in one statement on both sides.
	var bulk strings.Builder
	bulk.WriteString("INSERT INTO t(k,r,s) VALUES")
	for i := 0; i < 2000; i++ {
		if i > 0 {
			bulk.WriteString(",")
		}
		bulk.WriteString("(" + strconv.FormatInt(int64(i%37), 10) + "," +
			strconv.FormatFloat(float64(i)/4, 'g', -1, 64) + ",'x')")
	}
	bulkSQL := bulk.String()
	if _, err := db.Exec(bulkSQL); err != nil {
		t.Fatal(err)
	}
	runSQLite(t, oracle, bulkSQL+";\n")
	q := "SELECT k, count(*), sum(r) FROM t GROUP BY k ORDER BY k"
	want := strings.TrimSpace(runSQLite(t, oracle, q+";"))
	got := strings.TrimSpace(rowsTextSQLite(collect(t, mustQuery(t, db, q))))
	if got != want {
		t.Errorf("large grouping:\nours:\n%s\nC:\n%s", got, want)
	}
}
