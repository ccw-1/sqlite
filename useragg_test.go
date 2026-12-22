package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

type joinAgg struct{ parts []string }

func (a *joinAgg) Step(args []Value) error {
	if len(args) > 0 && args[0].Kind != KindNull {
		a.parts = append(a.parts, args[0].Text(EncUTF8))
	}
	return nil
}
func (a *joinAgg) Final() (Value, error) { return Text(strings.Join(a.parts, "-")), nil }

func TestUserAggregates(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "ua.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RegisterAggregate("joiner", 1, func() UserAggregate { return &joinAgg{} }); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(g INT, v TEXT); INSERT INTO t VALUES (1,'a'),(1,'b'),(2,'c'),(3,NULL)"); err != nil {
		t.Fatal(err)
	}
	queries := []struct{ q, want string }{
		{"SELECT joiner(v) FROM t", "a-b-c"},
		{"SELECT g,joiner(v) FROM t GROUP BY g ORDER BY g", "1|a-b\n2|c\n3|"},
		{"SELECT g,joiner(v) OVER (PARTITION BY g) FROM t ORDER BY g,v", "1|a-b\n1|a-b\n2|c\n3|"},
	}
	for _, tc := range queries {
		rows, err := db.Query(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.q, got, tc.want)
		}
	}
	db.SetGroupSpillGroups(2)
	rows, err := db.Query("SELECT g,joiner(v) FROM t GROUP BY g ORDER BY g")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1|a-b\n2|c\n3|" {
		t.Fatalf("spill: %q", got)
	}
}
