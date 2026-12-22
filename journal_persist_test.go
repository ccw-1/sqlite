package sqlite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJournalModePersistence(t *testing.T) {
	for _, mode := range []string{"memory", "truncate", "persist"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "j.db")
			db, err := Create(path, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("CREATE TABLE t(a INT)"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("PRAGMA journal_mode=" + mode); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO t VALUES (1)"); err != nil {
				t.Fatal(err)
			}
			jp := path + "-journal"
			st, err := os.Stat(jp)
			switch mode {
			case "memory":
				if !os.IsNotExist(err) {
					t.Fatalf("memory journal exists: %v", err)
				}
			case "truncate":
				if err != nil || st.Size() != 0 {
					t.Fatalf("truncate journal: %v size=%d", err, st.Size())
				}
			case "persist":
				if err != nil || st.Size() == 0 {
					t.Fatalf("persist journal: %v size=%d", err, st.Size())
				}
				b := make([]byte, 8)
				f, _ := os.Open(jp)
				f.ReadAt(b, 0)
				f.Close()
				if string(b) != strings.Repeat("\x00", 8) {
					t.Fatalf("persist magic not cleared: %x", b)
				}
			}
			if mode == "persist" {
				if _, err := db.Exec("PRAGMA journal_size_limit=4096"); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec("INSERT INTO t VALUES (2)"); err != nil {
					t.Fatal(err)
				}
				st, err := os.Stat(jp)
				if err != nil || st.Size() != 4096 {
					t.Fatalf("persist limit: %v size=%d", err, st.Size())
				}
				if _, err := db.Exec("PRAGMA journal_size_limit=0"); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec("INSERT INTO t VALUES (3)"); err != nil {
					t.Fatal(err)
				}
				st, err = os.Stat(jp)
				if err != nil || st.Size() != 0 {
					t.Fatalf("persist zero limit: %v size=%d", err, st.Size())
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db2, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db2.Close()
			rows, err := db2.Query("SELECT a FROM t")
			if err != nil {
				t.Fatal(err)
			}
			want := "1"
			if mode == "persist" {
				want = "1\n2\n3"
			}
			if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
				t.Fatalf("reopen data: %q want %q", got, want)
			}
		})
	}
}
