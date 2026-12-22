package sqlite

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestWideRowRoundTrip requires a row wider than the decoder's initial value slice to survive a
// read-modify-write. The decoder grew its value slice by two on every capacity boundary (append
// already extends the length, and the code then extended it again), so a record with nine or more
// values decoded with a phantom NULL, an UPDATE re-encoded it, and the extra column was written to
// the file. Found by FuzzDecodeRecord: "91 values from 89 bytes".
func TestWideRowRoundTrip(t *testing.T) {
	for _, ncol := range []int{8, 9, 12, 17, 33} {
		t.Run(strconv.Itoa(ncol)+" columns", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "w.db")
			db, err := Create(path, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var names []string
			names = append(names, "a")
			for i := 1; i < ncol; i++ {
				names = append(names, fmt.Sprintf("c%d", i))
			}
			mustExecT(t, db, "CREATE TABLE t("+strings.Join(names, ", ")+")")
			var vals []string
			for i := 0; i < ncol; i++ {
				vals = append(vals, strconv.Itoa(i+1))
			}
			mustExecT(t, db, "INSERT INTO t VALUES("+strings.Join(vals, ",")+")")
			// Read the row back: exactly ncol values, the last one ncol.
			rows := mustQuery(t, db, "SELECT * FROM t")
			if !rows.Next() {
				rows.Close()
				t.Fatalf("no row")
			}
			got := rows.Values()
			rows.Close()
			if len(got) != ncol {
				t.Fatalf("SELECT * returned %d values for %d columns", len(got), ncol)
			}
			// A read-modify-write of every column keeps the row intact.
			var sets []string
			for _, name := range names {
				sets = append(sets, name+"="+name)
			}
			mustExecT(t, db, "UPDATE t SET "+strings.Join(sets, ", "))
			db.Close()
			want := strings.Join(vals, "|")
			if out := strings.TrimSpace(runSQLite(t, path, "SELECT * FROM t;\nPRAGMA integrity_check;\n")); out != want+"\nok" {
				t.Fatalf("C reads:\n%s\nwant:\n%s\nok", out, want)
			}
		})
	}
}

// TestWideRowWithoutRowid is the same round trip for a WITHOUT ROWID table, whose records store the
// key columns first.
func TestWideRowWithoutRowid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wr.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE w(k TEXT PRIMARY KEY, a, b, c, d, e, f, g, h, i, j) WITHOUT ROWID")
	mustExecT(t, db, "INSERT INTO w VALUES('x',1,2,3,4,5,6,7,8,9,10)")
	mustExecT(t, db, "UPDATE w SET a=a, j=j")
	db.Close()
	if out := strings.TrimSpace(runSQLite(t, path, "SELECT * FROM w;\nPRAGMA integrity_check;\n")); out != "x|1|2|3|4|5|6|7|8|9|10\nok" {
		t.Fatalf("C reads:\n%s", out)
	}
}
