package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONGroupAggregates(t *testing.T) {
	if !oracleAtLeast(t, 3, 54) {
		t.Skip("oracle is older than 3.54")
	}

	path := filepath.Join(t.TempDir(), "jsong.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, v INT, k TEXT); INSERT INTO t VALUES (1,1,'a'),(1,NULL,'b'),(1,3,NULL),(2,4,'x'),(2,4,'x')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT json_group_array(v) FROM t WHERE g=1",
		"SELECT json_group_array(v) FROM t WHERE 0",
		"SELECT g, json_group_array(v) FROM t GROUP BY g ORDER BY g",
		"SELECT json_group_object(k, v) FROM t",
		"SELECT g, json_group_object(k, v) FROM t GROUP BY g ORDER BY g",
		"SELECT json_group_array(DISTINCT v) FROM t",
		"SELECT json_group_array(v) FILTER (WHERE v IS NOT NULL) FROM t",
		"SELECT g, json_group_array(v) OVER (PARTITION BY g) FROM t ORDER BY g, v",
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

func TestJSONGroupSpill(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "jsongspill.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetGroupSpillGroups(2)
	if _, err := db.Exec("CREATE TABLE t(g INT, v INT); INSERT INTO t VALUES (1,1),(1,2),(1,3),(2,4)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT g, json_group_array(v) FROM t GROUP BY g ORDER BY g")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1|[1,2,3]\n2|[4]" {
		t.Fatalf("spill: %q", got)
	}
}
