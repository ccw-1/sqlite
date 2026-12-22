package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// json_array_insert shifts the elements at and after the named index, unlike
// json_insert which leaves an existing element alone. Both behaviours, and the
// JSONB form, are compared with the C library.
func TestJSONArrayInsert(t *testing.T) {
	if !oracleHasFunction(t, "json_array_insert('[1,2]','$[0]',7)") {
		t.Skip("oracle has no json_array_insert")
	}
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "a.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ora := filepath.Join(dir, "c.db")
	for _, q := range []string{
		`SELECT json_array_insert('[1,2,3]','$[1]',9)`,
		`SELECT json_array_insert('[1,2,3]','$[#]',9)`,
		`SELECT json_array_insert('[1,2,3]','$[#-1]',9)`,
		`SELECT json_array_insert('[1,2,3]','$[5]',9)`,
		`SELECT json_array_insert('[1,2,3]','$[3]',9)`,
		`SELECT json_array_insert('[1,2]','$[0]',7)`,
		`SELECT json_array_insert('{}','$.a[0]',1)`,
		`SELECT json_array_insert('{"a":[1,2]}','$.a[1]',8)`,
		`SELECT json_array_insert('[[1]]','$[0][0]',5)`,
		`SELECT json_array_insert('[1]','$[0]',2,'$[0]',3)`,
		`SELECT json_array_insert('[1,2]','$[1]',8,'$[0]',7)`,
		`SELECT json(jsonb_array_insert('[1,2,3]','$[1]',9))`,
		`SELECT json_insert('[1,2,3]','$[1]',9)`,
		`SELECT json_insert('[1,2,3]','$[3]',9)`,
		`SELECT json_insert('{"a":1}','$.a',2)`,
		`SELECT json_set('[1,2,3]','$[1]',9)`,
		`SELECT json_replace('[1,2,3]','$[1]',9)`,
	} {
		got := strings.TrimSpace(queryText(t, db, q))
		want := strings.TrimSpace(runSQLite(t, ora, q+";"))
		if got != want {
			t.Errorf("%s:\n got %q\nwant %q", q, got, want)
		}
	}
	// A path that does not end at an array element is an error.
	if _, err := db.Query(`SELECT json_array_insert('{"a":1}','$.a',2)`); err == nil {
		t.Fatal("a member path should be refused")
	} else if !strings.Contains(err.Error(), "not an array element") {
		t.Fatalf("unexpected error: %v", err)
	}
}
