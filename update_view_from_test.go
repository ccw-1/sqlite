package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateViewFrom(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uvf.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := `CREATE TABLE base(id INT PRIMARY KEY, v INT);
INSERT INTO base VALUES (1,10),(2,20),(3,30);
CREATE TABLE src(id INT, w INT);
INSERT INTO src VALUES (1,11),(3,33),(4,44);
CREATE VIEW vw AS SELECT id,v FROM base;
CREATE TRIGGER tv INSTEAD OF UPDATE ON vw BEGIN UPDATE base SET v=new.v WHERE id=new.id; END;
UPDATE vw SET v=src.w FROM src WHERE vw.id=src.id;`
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	q := "SELECT id,v FROM base ORDER BY id"
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	want := strings.TrimSpace(runSQLite(t, path, q+";"))
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
