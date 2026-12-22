package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDecimalFunctions(t *testing.T) {
	if !oracleAtLeast(t, 3, 54) {
		t.Skip("oracle is older than 3.54")
	}

	path := filepath.Join(t.TempDir(), "dec.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT decimal('1.2000'), decimal('001.20'), decimal('1e3'), decimal('1.2e-3'), decimal('-0'), decimal(' 1.20 '), decimal('1.2x'), decimal('abc')",
		"SELECT decimal(5), decimal(0.5), decimal(1.2), decimal(NULL)",
		"SELECT decimal_add('1.2','3.4'), decimal_add('1.20','3.4'), decimal_add('1','2.0'), decimal_sub('1.2','1.20'), decimal_sub('3.40','1.20')",
		"SELECT decimal_mul('1.5','2'), decimal_mul('1.5','2.0'), decimal_mul('1.50','2.00'), decimal_mul('1.2','1.20'), decimal_mul('0.1','0.2')",
		"SELECT decimal_cmp('1.20','1.2'), decimal_cmp('1.2','1.3'), decimal_cmp('abc','0'), decimal_add('abc','1')",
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

func TestDecimalSum(t *testing.T) {
	path := filepath.Join(t.TempDir(), "decsum.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, x TEXT); INSERT INTO t VALUES (1,'1.20'),(1,'1.30'),(2,'2.5')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT decimal_sum(x) FROM t",
		"SELECT g, decimal_sum(x) FROM t GROUP BY g ORDER BY g",
		"SELECT g, x, decimal_sum(x) OVER (PARTITION BY g) FROM t ORDER BY g,x",
		"SELECT decimal_sum(DISTINCT x) FROM t",
		"SELECT decimal_sum(x) FROM t WHERE x='none'",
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
