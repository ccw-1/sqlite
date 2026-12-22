package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func joinFixture(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "join.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE a(id INTEGER PRIMARY KEY, name TEXT);
CREATE TABLE b(id INTEGER PRIMARY KEY, a_id INTEGER, val INTEGER);
INSERT INTO a VALUES (1,'one'),(2,'two'),(3,'three');
INSERT INTO b VALUES (1,1,10),(2,1,20),(3,2,30);
CREATE INDEX b_a ON b(a_id);
`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestJoinProbeSelection(t *testing.T) {
	db := joinFixture(t)
	defer db.Close()
	q, err := parseSelect("SELECT a.name,b.val FROM a JOIN b ON b.a_id=a.id ORDER BY a.id,b.id")
	if err != nil {
		t.Fatal(err)
	}
	ts, err := db.loadFrom(q)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.resolveJoin(ts); err != nil {
		t.Fatal(err)
	}
	probe, err := db.findJoinProbe(ts, 1, q.from[1].on, q.where, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if probe == nil {
		t.Fatal("no index join probe for b.a_id")
	}
}

func TestJoins(t *testing.T) {
	db := joinFixture(t)
	defer db.Close()
	queries := []string{
		"SELECT a.name,b.val FROM a JOIN b ON b.a_id=a.id ORDER BY a.id,b.id",
		"SELECT a.name,b.val FROM a LEFT JOIN b ON b.a_id=a.id ORDER BY a.id,b.id",
		"SELECT a.name,b.val FROM a,b WHERE b.a_id=a.id AND b.val>=20 ORDER BY a.id,b.id",
		"SELECT count(*) FROM a JOIN b ON b.a_id=a.id",
		"SELECT x.name,y.val FROM a AS x JOIN b AS y ON y.a_id=x.id ORDER BY x.id,y.id",
		"SELECT * FROM a JOIN b ON b.a_id=a.id ORDER BY a.id,b.id",
		"SELECT a.name,count(*),sum(b.val),avg(b.val) FROM a JOIN b ON b.a_id=a.id GROUP BY a.name ORDER BY a.name",
		"SELECT count(*),sum(b.val),min(b.val),max(b.val) FROM a JOIN b ON b.a_id=a.id",
		"SELECT a.name,count(*) FROM a JOIN b ON b.a_id=a.id GROUP BY a.name HAVING count(*) >= 2 ORDER BY a.name",
		"SELECT a.name,count(*) FROM a LEFT JOIN b ON b.a_id=a.id GROUP BY a.name ORDER BY a.name",
		"SELECT a.name,count(*) FROM a JOIN b ON b.a_id=a.id GROUP BY a.name ORDER BY count(*) DESC LIMIT 2",
	}
	for _, sql := range queries {
		rows, err := db.Query(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		got := rowsText(collect(t, rows))
		want := runSQLite(t, db.Path(), sql+"\n")
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", sql, got, want)
		}
	}
}
