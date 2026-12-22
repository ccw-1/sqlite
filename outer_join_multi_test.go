package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMultiRelationOuterJoins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oj.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE a(id INT, v TEXT); CREATE TABLE b(id INT, v TEXT); CREATE TABLE c(id INT, v TEXT); INSERT INTO a VALUES (1,'a1'),(2,'a2'); INSERT INTO b VALUES (2,'b2'),(3,'b3'); INSERT INTO c VALUES (1,'c1'),(3,'c3'),(4,'c4')"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT a.id,b.id,c.id FROM a LEFT JOIN b ON a.id=b.id RIGHT JOIN c ON a.id=c.id ORDER BY c.id, a.id, b.id",
		"SELECT a.id,b.id,c.id FROM a FULL JOIN b ON a.id=b.id FULL JOIN c ON b.id=c.id ORDER BY a.id, b.id, c.id",
		"SELECT count(*) FROM a LEFT JOIN b ON a.id=b.id RIGHT JOIN c ON b.id=c.id",
		"SELECT a.id,count(c.id) FROM a FULL JOIN b ON a.id=b.id LEFT JOIN c ON b.id=c.id GROUP BY a.id ORDER BY a.id",
		"SELECT a.id,b.id,c.id,row_number() OVER (ORDER BY c.id,a.id,b.id) FROM a LEFT JOIN b ON a.id=b.id RIGHT JOIN c ON a.id=c.id ORDER BY c.id,a.id,b.id",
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
}
