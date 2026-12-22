package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJournalModes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jm.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ set, want string }{
		{"off", "delete"}, {"memory", "memory"}, {"truncate", "truncate"},
		{"persist", "persist"}, {"delete", "delete"}, {"wal", "wal"}, {"delete", "delete"},
	} {
		rows, err := db.Query("PRAGMA journal_mode=" + tc.set)
		if err != nil {
			t.Fatalf("%s: %v", tc.set, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, "PRAGMA journal_mode="+tc.set+";"))
		if got != want || got != tc.want {
			t.Fatalf("%s: got %q ref %q want %q", tc.set, got, want, tc.want)
		}
		rows, err = db.Query("PRAGMA journal_mode")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != tc.want {
			t.Fatalf("%s getter = %q", tc.set, got)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("PRAGMA journal_mode")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "delete" {
		t.Fatalf("after reopen = %q", got)
	}
	rows, err = db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1" {
		t.Fatalf("rows = %q", got)
	}
}
