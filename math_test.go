package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMathFunctions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "math.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT round(acos(0.5),12), round(asin(0.5),12), round(atan(1),12), round(atan2(1,0),12), round(cos(0),12), round(sin(0),12), round(tan(0),12), round(cosh(0),12), round(sinh(0),12), round(tanh(0),12)",
		"SELECT round(acosh(2),12), round(asinh(1),12), round(atanh(0.5),12), round(exp(1),12), round(sqrt(9),12), round(ln(exp(1)),12), round(log(100),12), round(log(2,8),12), round(log10(1000),12), round(log2(8),12)",
		"SELECT mod(5,2), pow(2,10), power(2,3), round(pi(),12), round(degrees(pi()),12), round(radians(180),12)",
		"SELECT sqrt(-1) IS NULL, ln(0) IS NULL, acos(2) IS NULL, asin(2) IS NULL, acosh(0) IS NULL, atanh(2) IS NULL, pow(-1,0.5) IS NULL, mod(5,0) IS NULL, log(1,10) IS NULL, exp(1000)>1e308",
		"SELECT floor('x') IS NULL, floor('2.2'), sqrt('4'), sin('x') IS NULL, mod(x'3130',3), exp('x') IS NULL",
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
