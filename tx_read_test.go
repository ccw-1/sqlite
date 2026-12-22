package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestReadInsideWriteTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "txr.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Insert("t", Int(1)); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1" {
		t.Fatalf("uncommitted read: %q", got)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "" {
		t.Fatalf("after rollback: %q", got)
	}
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Insert("t", Int(2)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("after commit: %q", got)
	}
}

// TestTxAggregates checks grouped queries inside an explicit transaction,
// which used to evaluate the aggregate outside its group.
func TestTxAggregates(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "a.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 10; i++ {
		if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?)", i, "v"); err != nil {
			t.Fatal(err)
		}
	}
	checks := []struct{ sql, want string }{
		{"SELECT max(a), min(a), count(*), sum(a) FROM t", "10|1|10|55"},
		{"SELECT b, count(*) FROM t GROUP BY b", "v|10"},
		{"SELECT max(a) FROM t WHERE a < 5", "4"},
		{"SELECT count(*) FROM t HAVING count(*) > 5", "10"},
	}
	for _, c := range checks {
		rows, err := tx.Query(c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != c.want {
			t.Errorf("%s: got %q want %q", c.sql, got, c.want)
		}
	}
	tx.Rollback()
}
