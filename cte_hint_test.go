package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCTEMaterializationHints(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "ctehint.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	check := func(q, want string) {
		t.Helper()
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Fatalf("%s: got %q want %q", q, got, want)
		}
	}
	check("WITH c AS MATERIALIZED (SELECT 1 AS v) SELECT v FROM c", "1")
	check("WITH c AS NOT MATERIALIZED (SELECT 1 AS v) SELECT v FROM c", "1")
	check("WITH c(x) AS MATERIALIZED (SELECT 1) SELECT x FROM c", "1")
}
