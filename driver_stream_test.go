package sqlite

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The stream=1 DSN option makes queries lazy, and the engine is released when the
// rows are closed or drained. Without it the driver keeps materialising.
func TestDriverStreamOption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if _, err := db.Exec("INSERT INTO t VALUES(?,?)", i+1, "row"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	// A plain connection still materialises and compares equal.
	rows, err := db.Query("SELECT b FROM t ORDER BY a LIMIT 3")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	rows.Close()
	if strings.Join(got, ",") != "row0,row1,row2" {
		t.Fatalf("plain: %v", got)
	}

	sdb, err := sql.Open("sqlite", path+"?stream=1")
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	rows0, err := sdb.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	for rows0.Next() {
	}
	rows0.Close()
	// A streamed scan returns the same rows, and its rows can be closed early.
	srows, err := sdb.Query("SELECT a, b FROM t")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for srows.Next() {
		var a int64
		var b string
		if err := srows.Scan(&a, &b); err != nil {
			t.Fatal(err)
		}
		if b != "row"+strconv.Itoa(int(a)-1) {
			t.Fatalf("row %d: %q", a, b)
		}
		n++
		if n == 3 {
			break
		}
	}
	if err := srows.Close(); err != nil {
		t.Fatal(err)
	}
	// The engine must be usable again: this write would block on the shared
	// engine mutex if a stream had leaked.
	if _, err := sdb.Exec("INSERT INTO t VALUES(100,'x')"); err != nil {
		t.Fatalf("write after an early close: %v", err)
	}
	// Draining also releases it.
	srows, err = sdb.Query("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	for srows.Next() {
	}
	if err := srows.Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := sdb.Exec("INSERT INTO t VALUES(101,'y')"); err != nil {
		t.Fatalf("write after draining: %v", err)
	}
	srows.Close()
	// A query the stream cannot handle falls back and releases immediately.
	srows, err = sdb.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	for srows.Next() {
	}
	srows.Close()
	if _, err := sdb.Exec("INSERT INTO t VALUES(102,'z')"); err != nil {
		t.Fatalf("write after a fallback: %v", err)
	}
}

func TestDriverDSNOptions(t *testing.T) {
	for _, tc := range []struct {
		dsn    string
		path   string
		stream bool
		err    bool
	}{
		{"a.db", "a.db", false, false},
		{"a.db?stream=1", "a.db", true, false},
		{"a.db?_stream=true", "a.db", true, false},
		{"a.db?stream=0", "a.db", false, false},
		{"a.db?stream=yes&stream=no", "a.db", false, false},
		{"a.db?bogus=1", "", false, true},
		{"a.db?stream=maybe", "", false, true},
	} {
		path, stream, err := parseDSN(tc.dsn)
		if tc.err {
			if err == nil {
				t.Fatalf("%s: expected an error", tc.dsn)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.dsn, err)
		}
		if path != tc.path || stream != tc.stream {
			t.Fatalf("%s: %q %v, want %q %v", tc.dsn, path, stream, tc.path, tc.stream)
		}
	}
}
