package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUserFunctions(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "uf.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1),(2),(3)"); err != nil {
		t.Fatal(err)
	}
	if err := db.RegisterFunction("twice", 1, func(args []Value) (Value, error) {
		return Int(args[0].Int * 2), nil
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT twice(a) FROM t WHERE twice(a) > 2 ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "4\n6" {
		t.Fatalf("twice: %q", got)
	}
	if _, err := db.Query("SELECT twice(a,a) FROM t"); err == nil {
		t.Fatal("wrong arity accepted")
	}
	if err := db.RegisterFunction("cat", -1, func(args []Value) (Value, error) {
		var b strings.Builder
		for _, a := range args {
			b.WriteString(a.Text(EncUTF8))
		}
		return Text(b.String()), nil
	}); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT cat('a','b','c')")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "abc" {
		t.Fatalf("cat: %q", got)
	}
	if err := db.RegisterFunction("abs", 1, func(args []Value) (Value, error) {
		return Int(99), nil
	}); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT abs(-5)")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "99" {
		t.Fatalf("override: %q", got)
	}
	db.UnregisterFunction("abs", 1)
	rows, err = db.Query("SELECT abs(-5)")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "5" {
		t.Fatalf("restore: %q", got)
	}
}
