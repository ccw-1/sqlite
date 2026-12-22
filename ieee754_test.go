package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestIEEE754Functions(t *testing.T) {
	if !oracleAtLeast(t, 3, 54) {
		t.Skip("oracle lacks the extension functions")
	}
	path := filepath.Join(t.TempDir(), "ieee.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT ieee754(1.0), ieee754(0.5), ieee754(-2.0), ieee754(2,0), ieee754(181,-2)`,
		`SELECT ieee754_mantissa(1.0), ieee754_exponent(1.0), ieee754_mantissa(0.5), ieee754_exponent(0.5)`,
		`SELECT hex(ieee754_to_blob(1.0)), hex(ieee754_from_blob(x'3FF0000000000000'))`,
		`SELECT hex(ieee754_inc(1.0,1)), hex(ieee754_inc(1.0,-1)), ieee754_to_int(1.0), hex(ieee754_from_int(4607182418800017408))`,
		`SELECT strtod('1.5x'), strtod('abc'), strtod(NULL)`,
		`SELECT subtype(1), subtype(x'01'), sqlite_offset(1)`,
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
