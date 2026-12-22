package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

// A rowid lookup must find the row wherever it lives. The interior pages of a
// table b-tree carry the largest rowid of each child, so a seek that compared
// the wrong field used to land in the wrong leaf as soon as a table had more
// than one leaf.
func TestRowidSeekAcrossLeaves(t *testing.T) {
	for _, pageSize := range []int{512, 4096} {
		dir := t.TempDir()
		db, err := Create(filepath.Join(dir, "s.db"), Options{PageSize: pageSize})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
			t.Fatal(err)
		}
		const rows = 600
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		st, err := tx.Prepare("INSERT INTO t VALUES(NULL, ?)")
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= rows; i++ {
			if _, err := st.Exec("payload-" + strconv.Itoa(i)); err != nil {
				t.Fatal(err)
			}
		}
		st.Close()
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		// Every rowid is found by the alias, by rowid and in a range.
		for _, id := range []int{1, 2, 5, rows / 2, rows - 1, rows} {
			want := "payload-" + strconv.Itoa(id)
			if got := queryText(t, db, "SELECT b FROM t WHERE a = "+strconv.Itoa(id)); got != want && got != want+"\n" {
				t.Fatalf("page %d: a = %d gave %q, want %q", pageSize, id, got, want)
			}
			if got := queryText(t, db, "SELECT b FROM t WHERE rowid = "+strconv.Itoa(id)); got != want && got != want+"\n" {
				t.Fatalf("page %d: rowid = %d gave %q, want %q", pageSize, id, got, want)
			}
		}
		// Every row is reachable in a forward scan of the whole table.
		if got := queryText(t, db, "SELECT count(*) FROM t"); got != "600" && got != "600\n" {
			t.Fatalf("page %d: count %q", pageSize, got)
		}
		// A bounded range through the rowid planner.
		if got := queryText(t, db, "SELECT count(*) FROM t WHERE a >= 100 AND a < 200"); got != "100" && got != "100\n" {
			t.Fatalf("page %d: range count %q", pageSize, got)
		}
		// A reverse range.
		if got := queryText(t, db, "SELECT a FROM t WHERE a BETWEEN 500 AND 503 ORDER BY a DESC"); got != "503\n502\n501\n500" {
			t.Fatalf("page %d: reverse range %q", pageSize, got)
		}
		// Writes that seek to a rowid in the middle of the tree.
		if _, err := db.Exec("UPDATE t SET b = 'changed' WHERE a = 5"); err != nil {
			t.Fatal(err)
		}
		if got := queryText(t, db, "SELECT b FROM t WHERE a = 5"); got != "changed" && got != "changed\n" {
			t.Fatalf("page %d: update %q", pageSize, got)
		}
		if _, err := db.Exec("DELETE FROM t WHERE a = 5"); err != nil {
			t.Fatal(err)
		}
		if got := queryText(t, db, "SELECT count(*) FROM t WHERE a = 5"); got != "0" && got != "0\n" {
			t.Fatalf("page %d: delete %q", pageSize, got)
		}
		if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
			t.Fatalf("page %d: integrity %q", pageSize, got)
		}
		db.Close()
	}
}
