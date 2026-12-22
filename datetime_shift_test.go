package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDateNumericAndFloorShift(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dts.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT datetime(2460000.123456), datetime(2460000.123456,'floor')",
		"SELECT datetime(1700000000,'auto'), datetime(1700000000000,'auto'), datetime(1700000000,'unixepoch')",
		"SELECT date('2024-03-05','weekday 0'), date('2024-03-05','weekday 3')",
		"SELECT date('2024-01-31','+1 month','floor'), date('2024-03-31','-1 month','floor')",
		"SELECT date('2024-02-29','+1 year','floor'), date('2024-02-29','+1 year','ceiling')",
	}
	if oracleAtLeast(t, 3, 54) {
		queries = append(queries, "SELECT date('2024-03-05','weekday -1'), date('2024-03-04','weekday -1'), date('2024-03-05','weekday -3')")
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
