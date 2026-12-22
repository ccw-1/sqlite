package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWithBeforeDML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "withdml.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); CREATE TABLE log(x INT)"); err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		"WITH c(x) AS (SELECT 1 UNION ALL SELECT 2) INSERT INTO t SELECT x FROM c",
		"WITH c(x) AS (SELECT 3) UPDATE t SET a = a + 10 WHERE a IN (SELECT x FROM c)",
		"WITH c(x) AS (SELECT 2) DELETE FROM t WHERE a = (SELECT x FROM c)",
		"CREATE TRIGGER tr AFTER INSERT ON t BEGIN WITH c(x) AS (SELECT new.a) INSERT INTO log SELECT x FROM c; END",
		"INSERT INTO t VALUES (7)",
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	rows, err := db.Query("SELECT a FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1\n7" {
		t.Fatalf("t: %q", got)
	}
	rows, err = db.Query("SELECT x FROM log ORDER BY x")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "7" {
		t.Fatalf("log: %q", got)
	}
}
