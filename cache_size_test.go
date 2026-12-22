package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

func TestCacheSizePragma(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "cs.db"), Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a); INSERT INTO t VALUES (1),(2),(3)"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int64{100, -4096, 0} {
		rows, err := db.Query("PRAGMA cache_size=" + strconv.FormatInt(n, 10))
		if err != nil {
			t.Fatal(err)
		}
		_ = collect(t, rows)
		rows, err = db.Query("PRAGMA cache_size")
		if err != nil {
			t.Fatal(err)
		}
		got := collect(t, rows)
		if len(got) != 1 || got[0][0].Int != n {
			t.Fatalf("cache_size = %#v want %d", got, n)
		}
	}
	for i := 0; i < 100; i++ {
		rows, err := db.Query("SELECT count(*) FROM t")
		if err != nil {
			t.Fatal(err)
		}
		_ = collect(t, rows)
	}
}
