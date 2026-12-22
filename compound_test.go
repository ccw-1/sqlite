package sqlite

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func compoundRows(t *testing.T, db *DB, q string) []string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	lines := strings.Split(strings.TrimSpace(rowsText(collect(t, rows))), "\n")
	sort.Strings(lines)
	return lines
}

func TestCompoundSelects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compound.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT 1 UNION SELECT 2 UNION SELECT 1",
		"SELECT 1 UNION ALL SELECT 1 UNION ALL SELECT 2",
		"SELECT 1 INTERSECT SELECT 1",
		"SELECT 1 INTERSECT SELECT 2",
		"SELECT 1 UNION ALL SELECT 2 INTERSECT SELECT 2",
		"SELECT 1 EXCEPT SELECT 1",
		"SELECT 1 UNION SELECT 2 EXCEPT SELECT 1",
		"SELECT 1 UNION ALL SELECT 1 EXCEPT SELECT 1",
		"SELECT 1 UNION SELECT 1 UNION ALL SELECT 1",
	}
	for _, q := range queries {
		got := compoundRows(t, db, q)
		refText := strings.TrimSpace(runSQLite(t, path, q+";"))
		ref := strings.Split(refText, "\n")
		for i := range ref {
			ref[i] = strings.ReplaceAll(ref[i], "|", "")
		}
		sort.Strings(ref)
		if strings.Join(got, "\n") != strings.Join(ref, "\n") {
			t.Errorf("%s:\ngot  %v\nwant %v", q, got, ref)
		}
	}
}

func TestCompoundTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compound2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); CREATE TABLE u(a INT); INSERT INTO t VALUES (1),(2),(2),(3); INSERT INTO u VALUES (2),(3),(4)"); err != nil {
		t.Fatal(err)
	}
	check := func(q, want string) {
		t.Helper()
		got := strings.Join(compoundRows(t, db, q), "\n")
		if got != want {
			t.Fatalf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	check("SELECT a FROM t INTERSECT SELECT a FROM u", "2\n3")
	check("SELECT a FROM t EXCEPT SELECT a FROM u", "1")
	check("SELECT a FROM t UNION SELECT a FROM u", "1\n2\n3\n4")
	check("SELECT a FROM t UNION ALL SELECT a FROM u", "1\n2\n2\n2\n3\n3\n4")
	if _, err := db.Query("SELECT a FROM t INTERSECT SELECT a,a FROM u"); err == nil {
		t.Fatal("intersect column count mismatch accepted")
	}
	rows, err := db.Query("SELECT count(*) FROM (SELECT a FROM t EXCEPT SELECT a FROM u) x")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() || rows.Values()[0].Int != 1 {
		t.Fatalf("derived except: %v", rows.Values())
	}
	rows.Close()
}

func TestCompoundOrderAndLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compound3.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); CREATE TABLE u(a INT); INSERT INTO t VALUES (1),(2),(3); INSERT INTO u VALUES (2),(4)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a FROM t UNION SELECT a FROM u ORDER BY a",
		"SELECT a FROM t UNION SELECT a FROM u ORDER BY a DESC LIMIT 2",
		"SELECT a FROM t UNION SELECT a FROM u ORDER BY 1 DESC LIMIT 1 OFFSET 1",
		"SELECT a FROM t INTERSECT SELECT a FROM u ORDER BY 1",
		"SELECT a FROM t EXCEPT SELECT a FROM u ORDER BY a DESC",
		"SELECT a, a*2 AS b FROM t UNION ALL SELECT a, a*2 FROM u ORDER BY b DESC LIMIT 3",
		"SELECT a FROM t UNION SELECT NULL ORDER BY a NULLS LAST",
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
	for _, q := range []string{
		"SELECT a FROM t UNION SELECT a FROM u ORDER BY 3",
		"SELECT a FROM t UNION SELECT a FROM u ORDER BY a+0",
	} {
		if _, err := db.Query(q); err == nil {
			t.Fatalf("%s: expected error", q)
		}
	}
}
