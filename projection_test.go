package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestDirectProjection covers the fast path that projects the scanned row
// without rebuilding a value slice, including shapes that must not use it.
func TestDirectProjection(t *testing.T) {
	setup := `CREATE TABLE t(id INTEGER PRIMARY KEY, b TEXT, c INTEGER);
INSERT INTO t VALUES(1,'one',10),(2,'two',20),(3,NULL,30);
CREATE TABLE g(id INTEGER PRIMARY KEY, v INTEGER, d INT GENERATED ALWAYS AS (v*2) VIRTUAL);
INSERT INTO g(id,v) VALUES(1,10),(2,20);
CREATE TABLE w(k TEXT PRIMARY KEY, v INTEGER) WITHOUT ROWID;
INSERT INTO w(k,v) VALUES('a',1),('b',2);
`
	queries := []string{
		"SELECT id, b, c FROM t ORDER BY id",
		"SELECT * FROM t ORDER BY id",
		"SELECT b, id, c FROM t ORDER BY id",
		"SELECT id, b, c FROM t WHERE c > '15' ORDER BY id",
		"SELECT id+b, c FROM t ORDER BY id",
		"SELECT id AS x, b, c FROM t ORDER BY id",
		"SELECT t.id, t.b, t.c FROM t ORDER BY id",
		"SELECT k, v FROM w ORDER BY k",
		"SELECT * FROM w ORDER BY k",
		"SELECT v, k FROM w ORDER BY k",
		"SELECT id, v, d FROM g ORDER BY id",
		"SELECT * FROM g ORDER BY id",
		"SELECT id, v, d FROM g WHERE d = '20' ORDER BY id",
	}
	ourPath := filepath.Join(t.TempDir(), "ours.db")
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	oraPath := filepath.Join(t.TempDir(), "oracle.db")
	runSQLite(t, oraPath, setup)
	for _, q := range queries {
		want := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
