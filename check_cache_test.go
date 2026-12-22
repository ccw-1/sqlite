package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckAndGeneratedExprCache(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "c.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT CHECK (a > 0), b INT, g INT GENERATED ALWAYS AS (a + b) VIRTUAL, CHECK (b < 100))"); err != nil {
		t.Fatal(err)
	}
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	if len(tab.checkExprs) != 2 || tab.genExprs == nil {
		t.Fatalf("exprs not cached: checks %d gen %v", len(tab.checkExprs), tab.genExprs)
	}
	if _, err := db.Exec("INSERT INTO t(a, b) VALUES(2, 3)"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(queryText(t, db, "SELECT g FROM t")); got != "5" {
		t.Fatalf("generated: %q", got)
	}
	if _, err := db.Exec("INSERT INTO t(a, b) VALUES(-1, 3)"); err == nil {
		t.Fatal("column check not enforced")
	}
	if _, err := db.Exec("INSERT INTO t(a, b) VALUES(1, 300)"); err == nil {
		t.Fatal("table check not enforced")
	}
	// The parsed expressions are built once per table
	// (Table.prepareExprs) and shared by the schema clones, so a write or a
	// scan does not parse SQL for every row.
	tab2, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	if tab2.checkExprs == nil || len(tab2.checkExprs) != 2 {
		t.Fatalf("clone lost the cache")
	}
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN c INT DEFAULT 7 CHECK (c > 0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t(a, b) VALUES(3, 4)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t(a, b, c) VALUES(4, 5, -2)"); err == nil {
		t.Fatal("added check not enforced")
	}
}
