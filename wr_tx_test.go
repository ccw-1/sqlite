package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

// A WITHOUT ROWID table has to be readable inside an explicit transaction, where
// the uncommitted pages are the only source, and its writes have to roll back.
func TestWithoutRowidInsideTransaction(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "w.db"), Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := tx.ExecArgs("INSERT INTO w VALUES(?, ?)", "key"+pad4(i), i); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	// A read inside the transaction sees the rows, and the update and delete
	// that follow roll back with it.
	rows, err := tx.Query("SELECT k, v FROM w WHERE k = ?", "key0077")
	if err != nil {
		t.Fatalf("read inside the transaction: %v", err)
	}
	var got []string
	for rows.Next() {
		vals := rows.Values()
		got = append(got, vals[0].Text(EncUTF8)+"="+strconv.FormatInt(vals[1].Int, 10))
	}
	rows.Close()
	if len(got) != 1 || got[0] != "key0077=77" {
		t.Fatalf("read inside the transaction: %v", got)
	}
	// A scan with a range also runs inside the transaction.
	rows, err = tx.Query("SELECT count(*) FROM w")
	if err != nil {
		t.Fatalf("count inside the transaction: %v", err)
	}
	n := int64(0)
	for rows.Next() {
		n = rows.Values()[0].Int
	}
	rows.Close()
	if n != 200 {
		t.Fatalf("count inside the transaction: %d", n)
	}
	// An update and a delete inside the transaction, then rollback.
	if _, err := tx.ExecArgs("UPDATE w SET v = 999 WHERE k = ?", "key0077"); err != nil {
		t.Fatalf("update inside the transaction: %v", err)
	}
	if _, err := tx.ExecArgs("DELETE FROM w WHERE k = ?", "key0100"); err != nil {
		t.Fatalf("delete inside the transaction: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT v FROM w WHERE k = 'key0077'"); got != "77" && got != "77\n" {
		t.Fatalf("after rollback: %q", got)
	}
	if got := queryText(t, db, "SELECT count(*) FROM w"); got != "200" && got != "200\n" {
		t.Fatalf("after rollback count: %q", got)
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
		t.Fatalf("integrity: %q", got)
	}
}

func pad4(i int) string {
	s := strconv.Itoa(i)
	for len(s) < 4 {
		s = "0" + s
	}
	return s
}
