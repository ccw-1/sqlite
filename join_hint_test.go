package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestInnerJoinIndexHints(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "jh.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE a(x INT); CREATE TABLE b(x INT,y INT); CREATE INDEX i1 ON b(x,y); CREATE INDEX i2 ON b(x); INSERT INTO a VALUES (1),(2); INSERT INTO b VALUES (1,10),(2,20),(3,30)"); err != nil {
		t.Fatal(err)
	}
	query := func(q string) string {
		rows, err := db.Query("EXPLAIN QUERY PLAN " + q)
		if err != nil {
			t.Fatal(err)
		}
		return rowsText(collect(t, rows))
	}
	q := "SELECT a.x,b.y FROM a JOIN b INDEXED BY i1 ON a.x=b.x"
	if plan := query(q); !strings.Contains(plan, "USING COVERING INDEX i1") {
		t.Fatalf("hint plan:\n%s", plan)
	}
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1|10\n2|20" {
		t.Fatalf("hint rows: %q", got)
	}
	q = "SELECT a.x,b.y FROM a JOIN b NOT INDEXED ON a.x=b.x"
	if plan := query(q); strings.Contains(plan, "USING INDEX") || strings.Contains(plan, "AUTOMATIC") {
		t.Fatalf("not indexed plan:\n%s", plan)
	}
}
