package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestGroupSpill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spill.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, g INTEGER, v INTEGER)"); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	for i := 1; i <= 3000; i++ {
		if err := tx.InsertRowid("t", int64(i), Null(), Int(int64(i%80)), Int(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT g,count(*),sum(v),avg(v),min(v),max(v) FROM t GROUP BY g ORDER BY g",
		"SELECT g,sum(v) FROM t GROUP BY g HAVING sum(v)>1000 ORDER BY g",
		"SELECT g,count(*) FROM t GROUP BY g ORDER BY count(*) DESC,g LIMIT 10",
	}
	// Baseline without spill.
	db.SetGroupSpillGroups(0)
	base := make([]string, len(queries))
	for i, sql := range queries {
		rows, err := db.Query(sql)
		if err != nil {
			t.Fatal(err)
		}
		base[i] = rowsText(collect(t, rows))
	}
	db.SetGroupSpillGroups(3)
	for i, sql := range queries {
		rows, err := db.Query(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		got := rowsText(collect(t, rows))
		if got != base[i] {
			t.Errorf("%s:\nspill:\n%s\nbase:\n%s", sql, got, base[i])
		}
		want := runSQLite(t, db.Path(), sql+"\n")
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s sqlite:\ngot:\n%s\nwant:\n%s", sql, got, want)
		}
	}
}

func TestGroupSpillJoin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spilljoin.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE a(id INTEGER PRIMARY KEY, g INTEGER);
CREATE TABLE b(a_id INTEGER, v INTEGER);
`); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	for i := 1; i <= 500; i++ {
		if err := tx.InsertRowid("a", int64(i), Null(), Int(int64(i%20))); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 3; j++ {
			if _, err := tx.Insert("b", Int(int64(i)), Int(int64(j+i))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	sql := "SELECT a.g,count(*),sum(b.v) FROM a JOIN b ON b.a_id=a.id GROUP BY a.g ORDER BY a.g"
	db.SetGroupSpillGroups(0)
	rows, err := db.Query(sql)
	if err != nil {
		t.Fatal(err)
	}
	base := rowsText(collect(t, rows))
	db.SetGroupSpillGroups(2)
	rows, err = db.Query(sql)
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	if got != base {
		t.Fatalf("join spill:\nspill:\n%s\nbase:\n%s", got, base)
	}
	want := runSQLite(t, db.Path(), sql+"\n")
	if strings.TrimSpace(got) != strings.TrimSpace(want) {
		t.Fatalf("join spill sqlite:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

var _ = fmt.Sprintf
