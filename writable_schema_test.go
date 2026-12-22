package sqlite

import (
	"path/filepath"
	"testing"
)

func TestWritableSchemaPragma(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "ws.db"), Options{})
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
		if got := rowsText(collect(t, rows)); got != want {
			t.Fatalf("%s = %q, want %q", q, got, want)
		}
	}
	if _, err := db.Exec("PRAGMA writable_schema=ON"); err != nil {
		t.Fatal(err)
	}
	check("PRAGMA writable_schema", "1\n")
	if _, err := db.Exec("PRAGMA writable_schema=RESET"); err != nil {
		t.Fatal(err)
	}
	check("PRAGMA writable_schema", "0\n")
	if _, err := db.Exec("PRAGMA writable_schema=1"); err != nil {
		t.Fatal(err)
	}
	check("PRAGMA writable_schema", "1\n")
	if _, err := db.Exec("PRAGMA writable_schema=0"); err != nil {
		t.Fatal(err)
	}
	check("PRAGMA writable_schema", "0\n")
}
