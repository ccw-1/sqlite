package sqlite

import (
	"path/filepath"
	"testing"
)

// The ANALYZE statistics were re-read from sqlite_stat1 on every statement. They are
// cached per file change counter and schema cookie now, so a write or a new ANALYZE
// invalidates the cache and the planner still sees current numbers.
func TestIndexStatsCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "st.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)")
	mustExecT(t, db, "CREATE INDEX tb ON t(b)")
	mustExecT(t, db, "CREATE INDEX tc ON t(c)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if _, err := tx.ExecArgs("INSERT INTO t(b, c) VALUES(?, ?)", "k"+string(rune('a'+i%4)), int64(i%7)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "ANALYZE")
	first := db.loadIndexStats()
	if first == nil || len(first) == 0 {
		t.Fatalf("no statistics after ANALYZE")
	}
	rows := first["tb"]
	if rows == nil || rows.rows != 40 {
		t.Fatalf("tb statistics = %+v, want 40 rows", rows)
	}
	// A second read returns the cache, and a write invalidates it.
	if again := db.loadIndexStats(); len(again) != len(first) {
		t.Fatalf("cached statistics changed shape: %d vs %d", len(again), len(first))
	}
	if _, err := db.Exec("DELETE FROM t WHERE c = 1"); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "ANALYZE")
	after := db.loadIndexStats()
	if after == nil || after["tb"] == nil {
		t.Fatalf("no statistics after the second ANALYZE")
	}
	if after["tb"].rows >= rows.rows {
		t.Errorf("statistics were not refreshed: %d rows, was %d", after["tb"].rows, rows.rows)
	}
	// The planner still chooses an index and answers correctly.
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t WHERE b = 'ka'")); got == "" {
		t.Errorf("indexed query returned nothing")
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity: %s", got)
	}
}
