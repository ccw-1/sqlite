package sqlite

import (
	"path/filepath"
	"sync"
	"testing"
)

// Review finding F7: two writable handles on one path made every read refresh, and
// two concurrent refreshes raced on db.wal and the header; a PRAGMA setter beside a
// query raced on the pragma map, which Go can panic on. Both are serialised now.
// Run with -race for the check.
func TestConcurrentRefreshAndPragma(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "race.db")
	db1, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	mustExecT(t, db1, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db1, "INSERT INTO t VALUES(1,'x')")
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for k := 0; k < 40; k++ {
				rows, err := db2.Query("SELECT count(*) FROM t")
				if err != nil {
					t.Errorf("query: %v", err)
					return
				}
				rows.Close()
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for k := 0; k < 40; k++ {
				if _, err := db1.Exec("PRAGMA threads=2"); err != nil {
					t.Errorf("pragma: %v", err)
					return
				}
				rows, err := db1.Query("SELECT count(*) FROM t")
				if err != nil {
					t.Errorf("query on the writer: %v", err)
					return
				}
				rows.Close()
			}
		}(i)
	}
	wg.Wait()
}
