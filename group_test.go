package sqlite

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func groupFixture(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "group.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 100; i++ {
		if err := tx.InsertRowid("t", int64(i), Null(), Text(fmt.Sprintf("v%03d", i)), Int(int64(i%7))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return db
}

func rowsText(rows [][]Value) string {
	var b strings.Builder
	for _, r := range rows {
		for i, v := range r {
			if i > 0 {
				b.WriteByte('|')
			}
			switch v.Kind {
			case KindNull:
			case KindInt:
				fmt.Fprintf(&b, "%d", v.Int)
			case KindFloat:
				txt := strconv.FormatFloat(v.Float, 'g', -1, 64)
				if !strings.ContainsAny(txt, ".eE") {
					txt += ".0"
				}
				b.WriteString(txt)
			default:
				b.Write(v.Bytes)
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func TestGroupByAndAggregates(t *testing.T) {
	db := groupFixture(t)
	defer db.Close()
	queries := []string{
		"SELECT count(*),sum(c),avg(c),min(b),max(b),total(c) FROM t",
		"SELECT c,count(*),sum(a),min(b),max(b) FROM t GROUP BY c ORDER BY c",
		"SELECT c,count(*) AS n FROM t GROUP BY c HAVING count(*) > 10 ORDER BY c",
		"SELECT c,sum(a) FROM t GROUP BY c ORDER BY sum(a) DESC LIMIT 5",
		"SELECT DISTINCT c FROM t ORDER BY c",
		"SELECT sum(c) FROM t",
		"SELECT c,sum(c) FROM t GROUP BY c ORDER BY c LIMIT 3 OFFSET 2",
		"SELECT count(*) FROM t WHERE c > 3",
		"SELECT c+1,count(*) FROM t GROUP BY c+1 ORDER BY c+1",
		"SELECT sum(c)+10,count(*)*2 FROM t",
		"SELECT c,count(*) FROM t GROUP BY c HAVING sum(a) > 100 ORDER BY c",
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

func TestAggregatesOnEmptyTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, c INTEGER)"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT count(*),sum(c),avg(c),min(c),max(c),total(c) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	want := runSQLite(t, db.Path(), "SELECT count(*),sum(c),avg(c),min(c),max(c),total(c) FROM t;\n")
	if strings.TrimSpace(got) != strings.TrimSpace(want) {
		t.Fatalf("empty aggregate:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
