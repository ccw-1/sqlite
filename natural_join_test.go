package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestNaturalAndUsingJoins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "natural.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE a(id INT, x TEXT, z INT);
		CREATE TABLE b(id INT, y TEXT, z INT);
		CREATE TABLE c(id INT, w TEXT);
		INSERT INTO a VALUES (1,'a1',10),(2,'a2',20),(3,'a3',30);
		INSERT INTO b VALUES (2,'b2',20),(3,'b3',30),(4,'b4',40);
		INSERT INTO c VALUES (3,'c3'),(4,'c4')`); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT * FROM a NATURAL JOIN b ORDER BY id",
		"SELECT id, x, y FROM a NATURAL JOIN b ORDER BY id",
		"SELECT a.id, b.id, z FROM a NATURAL JOIN b ORDER BY a.id",
		"SELECT * FROM a JOIN b USING (id) ORDER BY id",
		"SELECT * FROM a JOIN b USING (id, z) ORDER BY id",
		"SELECT id, x, y, b.z FROM a JOIN b USING (id) ORDER BY id",
		"SELECT * FROM a NATURAL JOIN b NATURAL JOIN c ORDER BY id",
		"SELECT * FROM a LEFT JOIN b USING (id) ORDER BY id",
		"SELECT a.id AS aid, b.id AS bid FROM a LEFT JOIN b USING (id) ORDER BY a.id",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	for _, q := range []string{
		"SELECT * FROM a JOIN b USING (nope)",
		"SELECT * FROM a NATURAL JOIN b ON a.id=b.id",
		"SELECT * FROM a NATURAL CROSS JOIN b",
	} {
		if _, err := db.Query(q); err == nil {
			t.Errorf("%s: expected error", q)
		}
	}
}
