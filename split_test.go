package sqlite

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
)

func TestManyRowsAndInteriorSplits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "many.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTable("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(7))
	ids := r.Perm(5000)
	for _, id := range ids {
		body := strings.Repeat("x", id%250)
		if err := tx.InsertRowid("t", int64(id+1), Null(), Text(body), Int(int64(id)*3)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*),sum(c),min(a),max(a) FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "5000|37492500|1|5000") {
		t.Fatalf("sqlite output:\n%s", out)
	}
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	if err := db.ScanTable(tab, func(_ int64, _ []Value) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	if n != 5000 {
		t.Fatalf("scan rows %d", n)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRecordEncodingLargeHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wide.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	cols := make([]string, 200)
	for i := range cols {
		cols[i] = fmt.Sprintf("c%d", i)
	}
	if _, err := db.CreateTable("CREATE TABLE w(" + strings.Join(cols, ",") + ")"); err != nil {
		t.Fatal(err)
	}
	vals := make([]Value, len(cols))
	for i := range vals {
		switch i % 5 {
		case 0:
			vals[i] = Int(int64(i))
		case 1:
			vals[i] = Text(fmt.Sprintf("v%d", i))
		case 2:
			vals[i] = Float(float64(i) + 0.25)
		case 3:
			vals[i] = Blob([]byte{byte(i), 0, 255})
		default:
			vals[i] = Null()
		}
	}
	if _, err := db.Insert("w", vals...); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT c0,c1,c2,length(c3),c4,c199 FROM w;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "0|v1|2.25|3||") {
		t.Fatalf("sqlite output:\n%s", out)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tab, err := db.Table("w")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ScanTable(tab, func(_ int64, got []Value) error {
		if got[0].Int != 0 || got[1].Text(db.Encoding()) != "v1" || got[2].Float != 2.25 {
			t.Fatalf("decoded: %#v", got[:5])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
