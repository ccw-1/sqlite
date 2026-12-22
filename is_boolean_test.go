package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestIsTrueFalse(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "isbool.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b TEXT); INSERT INTO t VALUES (2,'x'),(0,'1'),(NULL,NULL)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT NULL IS TRUE, NULL IS NOT TRUE, NULL IS FALSE, NULL IS NOT FALSE",
		"SELECT 2 IS TRUE, 0 IS FALSE, '1' IS TRUE, 'x' IS FALSE, 'x' IS NOT TRUE",
		"SELECT a IS TRUE, a IS FALSE, a IS NOT TRUE, a IS NOT FALSE FROM t ORDER BY a",
		"SELECT count(*) FROM t WHERE a IS TRUE",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, filepath.Join(filepath.Dir(db.path), "isbool.db"), q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
