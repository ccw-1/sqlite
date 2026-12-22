package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDecimalExpFunctions(t *testing.T) {
	if !oracleAtLeast(t, 3, 54) {
		t.Skip("oracle lacks decimal_exp")
	}
	path := filepath.Join(t.TempDir(), "de.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT decimal_exp('0'), decimal_exp('1'), decimal_exp('-0.00123'), decimal_exp('123456'), decimal_exp(NULL), decimal_exp(1.5)`,
		`SELECT decimal_exp(0.1), decimal_exp(1e20), decimal_exp('1.2300'), decimal_exp('00012.30'), decimal_exp('.5'), decimal_exp('1e3')`,
		`SELECT decimal_pow2(0), decimal_pow2(1), decimal_pow2(-10), decimal_pow2(100), decimal_pow2(1.5), decimal_pow2('x')`,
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
