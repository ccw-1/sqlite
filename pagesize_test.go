package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestPageSizes(t *testing.T) {
	for _, ps := range []int{512, 1024, 2048, 4096, 8192, 16384, 32768, 65536} {
		t.Run(fmt.Sprint(ps), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), fmt.Sprintf("p%d.db", ps))
			db, err := Create(path, Options{PageSize: ps})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES (1,'one'),(2,'two')"); err != nil {
				db.Close()
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			out := runSQLite(t, path, "PRAGMA integrity_check; PRAGMA page_size; SELECT count(*) FROM t;")
			if !strings.Contains(out, "ok") || !strings.Contains(out, fmt.Sprint(ps)) || !strings.Contains(out, "2") {
				t.Fatalf("page size %d:\n%s", ps, out)
			}
		})
	}
}
