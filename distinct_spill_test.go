package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDistinctAggregateSpillMatchesMemory(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "dspill.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(g INT, v TEXT, n INT); INSERT INTO t VALUES (1,'a',3),(1,'b',1),(1,'a',3),(2,'x',2),(2,'x',2),(2,'y',1),(3,NULL,5)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT g,count(DISTINCT v),count(*) FROM t GROUP BY g ORDER BY g",
		"SELECT g,sum(DISTINCT n),avg(DISTINCT n),min(DISTINCT n),max(DISTINCT n) FROM t GROUP BY g ORDER BY g",
		"SELECT g,group_concat(DISTINCT v) FROM t GROUP BY g ORDER BY g",
		"SELECT g,group_concat(DISTINCT v ORDER BY v DESC) FROM t GROUP BY g ORDER BY g",
		"SELECT g,json_group_array(DISTINCT v) FROM t GROUP BY g ORDER BY g",
		"SELECT g,count(DISTINCT v) FROM t GROUP BY g HAVING count(DISTINCT v)>1 ORDER BY g",
	}
	db.SetGroupSpillGroups(0)
	var want []string
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, strings.TrimSpace(rowsText(collect(t, rows))))
	}
	db.SetGroupSpillGroups(2)
	for i, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		if got != want[i] {
			t.Errorf("%s:\nspill:\n%s\nmemory:\n%s", q, got, want[i])
		}
	}
}
