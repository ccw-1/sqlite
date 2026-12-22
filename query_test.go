package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func queryFixture(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "q.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTable("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL, d BLOB)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 10; i++ {
		var d Value
		if i%3 == 0 {
			d = Blob([]byte{byte(i)})
		} else {
			d = Null()
		}
		if _, err := tx.Insert("t", Int(int64(i)), Text(string(rune('a'+i-1))), Float(float64(i)/2), d); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return db
}

func collect(t *testing.T, rows *Rows) [][]Value {
	t.Helper()
	defer rows.Close()
	var out [][]Value
	for rows.Next() {
		out = append(out, append([]Value(nil), rows.Values()...))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestQueryBasics(t *testing.T) {
	db := queryFixture(t)
	defer db.Close()
	rows, err := db.Query("SELECT * FROM t")
	if err != nil {
		t.Fatal(err)
	}
	got := collect(t, rows)
	if len(got) != 10 || len(rows.Columns()) != 4 {
		t.Fatalf("rows %d cols %v", len(got), rows.Columns())
	}
	rows, err = db.Query("SELECT rowid, b AS name FROM t WHERE a >= 3 AND a <= 5 ORDER BY a DESC LIMIT 2")
	if err != nil {
		t.Fatal(err)
	}
	got = collect(t, rows)
	if len(got) != 2 || got[0][0].Int != 5 || got[0][1].Text(EncUTF8) != "e" {
		t.Fatalf("filtered: %#v", got)
	}
	rows, err = db.Query("SELECT count(*) FROM t WHERE a > 4")
	if err != nil {
		t.Fatal(err)
	}
	got = collect(t, rows)
	if len(got) != 1 || got[0][0].Int != 6 {
		t.Fatalf("count: %#v", got)
	}
	rows, err = db.Query("SELECT a,b FROM t WHERE d IS NOT NULL ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	got = collect(t, rows)
	if len(got) != 3 || got[0][0].Int != 3 {
		t.Fatalf("IS NOT NULL: %#v", got)
	}
	rows, err = db.Query("SELECT b FROM t WHERE a = ? OR a = ? ORDER BY a", 2, 7)
	if err != nil {
		t.Fatal(err)
	}
	got = collect(t, rows)
	if len(got) != 2 || got[0][0].Text(EncUTF8) != "b" || got[1][0].Text(EncUTF8) != "g" {
		t.Fatalf("args: %#v", got)
	}
}

func TestQueryScan(t *testing.T) {
	db := queryFixture(t)
	defer db.Close()
	rows, err := db.Query("SELECT a,b,c,d FROM t WHERE a = 3")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("no row")
	}
	var a int64
	var b string
	var c float64
	var d []byte
	var nul sql.NullString
	if err := rows.Scan(&a, &b, &c, &d); err != nil {
		t.Fatal(err)
	}
	if a != 3 || b != "c" || c != 1.5 || len(d) != 1 {
		t.Fatalf("scan %d %q %f %v", a, b, c, d)
	}
	_ = nul
}
