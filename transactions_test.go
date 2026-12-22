package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// Review findings F3 and F4: transaction control and savepoints must work through
// ExecArgs (the path database/sql always uses) and through a *Tx, and releasing the
// outermost savepoint must commit the transaction it opened.
func TestTransactionControlThroughExecArgs(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "tx.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	for _, s := range []string{"BEGIN", "INSERT INTO t VALUES(1,'a')", "COMMIT"} {
		if _, err := db.ExecArgs(s); err != nil {
			t.Fatalf("ExecArgs(%q): %v", s, err)
		}
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t")); got != "1" {
		t.Fatalf("count = %q, want 1", got)
	}
	// A rolled back transaction leaves nothing.
	for _, s := range []string{"BEGIN", "INSERT INTO t VALUES(2,'b')", "ROLLBACK"} {
		if _, err := db.ExecArgs(s); err != nil {
			t.Fatalf("ExecArgs(%q): %v", s, err)
		}
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t")); got != "1" {
		t.Fatalf("count after rollback = %q, want 1", got)
	}
	// END is COMMIT.
	for _, s := range []string{"BEGIN", "INSERT INTO t VALUES(3,'c')", "END"} {
		if _, err := db.ExecArgs(s); err != nil {
			t.Fatalf("ExecArgs(%q): %v", s, err)
		}
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t")); got != "2" {
		t.Fatalf("count after END = %q, want 2", got)
	}
}

func TestTransactionVerbsOnTx(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "tx2.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"SAVEPOINT s1",
		"INSERT INTO t VALUES(1,'a')",
		"SAVEPOINT s2",
		"INSERT INTO t VALUES(2,'b')",
		"ROLLBACK TO s2",
		"RELEASE s2",
		"ROLLBACK TO s1",
		"RELEASE s1",
		"INSERT INTO t VALUES(3,'c')",
	} {
		if _, err := tx.Exec(s); err != nil {
			t.Fatalf("tx.Exec(%q): %v", s, err)
		}
	}
	if _, err := tx.Exec("BEGIN"); err == nil || !strings.Contains(err.Error(), "within a transaction") {
		t.Fatalf("tx BEGIN: %v", err)
	}
	if _, err := tx.Exec("COMMIT"); err != nil {
		t.Fatalf("tx COMMIT: %v", err)
	}
	if got := trimRows(queryText(t, db, "SELECT a FROM t ORDER BY a")); got != "3" {
		t.Fatalf("rows = %q, want 3", got)
	}
	// After the commit the transaction is done.
	if _, err := tx.Exec("SAVEPOINT x"); err == nil {
		t.Fatal("a committed transaction accepted a savepoint")
	}
}

// Releasing the outermost savepoint commits the transaction it opened, so a second
// handle sees the row and a later BEGIN works. A savepoint released inside an
// explicit BEGIN must not commit.
func TestSavepointReleaseCommits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sp.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	if _, err := db.Exec("SAVEPOINT s"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES(1,'a')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("RELEASE s"); err != nil {
		t.Fatal(err)
	}
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, other, "SELECT count(*) FROM t")); got != "1" {
		t.Fatalf("a second handle sees %q rows, want 1", got)
	}
	other.Close()
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatalf("BEGIN after releasing the outermost savepoint: %v", err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES(2,'b')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("SAVEPOINT inner"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES(3,'c')"); err != nil {
		t.Fatal(err)
	}
	// Releasing a savepoint inside an explicit transaction must not commit it.
	if _, err := db.Exec("RELEASE inner"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM t")); got != "1" {
		t.Fatalf("count after rollback = %q, want 1 (the inner savepoint must not have committed)", got)
	}
}

// database/sql owns transactions: BeginTx, Savepoint and Rollback work, and a SQL
// level BEGIN through the pool is refused rather than shared by every connection.
func TestDriverTransactions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "driver.db")
	sdb, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	if _, err := sdb.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tx, err := sdb.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT s1"); err != nil {
		t.Fatalf("driver SAVEPOINT: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO t VALUES(1,'a')"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "RELEASE s1"); err != nil {
		t.Fatalf("driver RELEASE: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := sdb.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("count = %d, want 1", n)
	}
	// A SQL level BEGIN through the pool is refused with a hint.
	if _, err := sdb.Exec("BEGIN"); err == nil ||
		!strings.Contains(err.Error(), "use Begin/BeginTx") {
		t.Fatalf("driver BEGIN: %v", err)
	}
}
