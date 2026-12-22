package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestIgnoreCheckConstraints(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "ic.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT CHECK(a > 0), b INT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (-1, 1)"); err == nil {
		t.Fatal("CHECK accepted while enabled")
	}
	if _, err := db.Exec("PRAGMA ignore_check_constraints=ON"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (-1, 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET a=-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (-3, NULL)"); err == nil {
		t.Fatal("NOT NULL accepted while ignoring checks")
	}
	rows, err := db.Query("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "-2" {
		t.Fatalf("rows %q", got)
	}
	if _, err := db.Exec("PRAGMA ignore_check_constraints=OFF"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (-3, 1)"); err == nil {
		t.Fatal("CHECK accepted after disabling")
	}
	if _, err := db.Exec("BEGIN; PRAGMA ignore_check_constraints=ON; INSERT INTO t VALUES (-4,1); COMMIT"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA ignore_check_constraints=ON"); err != nil {
		t.Fatal(err)
	}
}
