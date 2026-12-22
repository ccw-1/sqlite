package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDropColumnForeignKeyOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dfk.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE p(a INT UNIQUE, b INT); CREATE TABLE c(x INT REFERENCES p(a), z INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE c DROP COLUMN x"); err != nil {
		t.Fatalf("inline single-column FK should be removed: %v", err)
	}
	q := "SELECT sql FROM sqlite_master WHERE name='c'"
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := strings.TrimSpace(runSQLite(t, path, q+";"))
	if got != want {
		t.Fatalf("schema:\ngot:\n%s\nwant:\n%s", got, want)
	}
	for _, setup := range []string{
		"CREATE TABLE p2(a INT UNIQUE, b INT); CREATE TABLE c2(x INT, z INT, FOREIGN KEY(x) REFERENCES p2(a))",
		"CREATE TABLE p3(a INT, b INT, UNIQUE(a,b)); CREATE TABLE c3(x INT, y INT, z INT, FOREIGN KEY(x,y) REFERENCES p3(a,b))",
	} {
		if _, err := db.Exec(setup); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("ALTER TABLE c2 DROP COLUMN x"); err == nil {
		t.Fatal("table-level single-column FK should refuse")
	}
	if _, err := db.Exec("ALTER TABLE c3 DROP COLUMN x"); err == nil {
		t.Fatal("composite FK should refuse")
	}
	if _, err := db.Exec("ALTER TABLE p DROP COLUMN a"); err == nil {
		t.Fatal("parent key referenced by a child should refuse")
	}
}
