package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTempPragmaMetadata(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "tp.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); CREATE TEMP TABLE t(b TEXT, c INT); CREATE INDEX ti ON t(b)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("PRAGMA table_info(t)")
	if err != nil {
		t.Fatal(err)
	}
	text := rowsText(collect(t, rows))
	if !strings.Contains(text, "b|TEXT") || strings.Contains(text, "a|INT") {
		t.Fatalf("table_info temp:\n%s", text)
	}
	rows, err = db.Query("PRAGMA index_list(t)")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rowsText(collect(t, rows)), "ti") {
		t.Fatal("temp index missing")
	}
	rows, err = db.Query("PRAGMA index_info(ti)")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rowsText(collect(t, rows)), "b") {
		t.Fatal("temp index info missing")
	}
}
