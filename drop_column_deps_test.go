package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDropColumnDependencies(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "dropd.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT CHECK(a>0), b TEXT); INSERT INTO t VALUES (1,'x')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t DROP COLUMN a"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT b FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "x" {
		t.Fatalf("rows %q", got)
	}
	if _, err := db.Exec("CREATE VIEW v AS SELECT b FROM t"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t DROP COLUMN b"); err == nil {
		t.Fatal("drop of view column accepted")
	}
	if _, err := db.Exec("DROP VIEW v; CREATE TABLE trg(x TEXT); CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO trg VALUES(new.b); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t DROP COLUMN b"); err == nil {
		t.Fatal("drop of trigger column accepted")
	}
}
