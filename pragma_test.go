package sqlite

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestPragmaHeaderAndCounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pragma.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
PRAGMA user_version = 7;
PRAGMA application_id = 12345;
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);
INSERT INTO t VALUES (1,'x'),(2,'y');
`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ sql, want string }{
		{"PRAGMA user_version", "7"},
		{"PRAGMA application_id", "12345"},
		{"PRAGMA page_size", "4096"},
		{"PRAGMA page_count", "2"},
		{"PRAGMA freelist_count", "0"},
		{"PRAGMA encoding", "UTF-8"},
		{"PRAGMA journal_mode", "delete"},
	} {
		rows, err := db.Query(c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		if !rows.Next() {
			t.Fatalf("%s returned no row", c.sql)
		}
		v := rows.Values()[0]
		got := v.Text(EncUTF8)
		if v.Kind == KindInt {
			got = strconv.FormatInt(v.Int, 10)
		}
		if got != c.want {
			t.Fatalf("%s = %v, want %s", c.sql, rows.Values(), c.want)
		}
		rows.Close()
	}
	out := runSQLite(t, path, "PRAGMA user_version; PRAGMA application_id; PRAGMA integrity_check;")
	if !strings.Contains(out, "7") || !strings.Contains(out, "12345") || !strings.Contains(out, "ok") {
		t.Fatalf("SQLite sees:\n%s", out)
	}
}

func TestPragmaTableAndIndexInfo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pragma2.db")
	sql := `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT NOT NULL DEFAULT 'z', c INT);
CREATE UNIQUE INDEX ti ON t(b COLLATE NOCASE DESC);
CREATE INDEX te ON t(lower(b));
CREATE INDEX tp ON t(c) WHERE c > 0;
`
	runSQLite(t, path, sql)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("PRAGMA table_info(t)")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatal("table_info returned no rows")
	}
	v := rows.Values()
	if v[1].Text(EncUTF8) != "a" || v[5].Int != 1 {
		t.Fatalf("table_info first row: %v", v)
	}
	rows.Close()
	rows, err = db.Query("PRAGMA table_info(t)")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		v := rows.Values()
		if v[1].Text(EncUTF8) == "b" && (v[3].Int != 1 || v[4].Text(EncUTF8) != "'z'") {
			t.Fatalf("b info: %v", v)
		}
	}
	rows.Close()

	rows, err = db.Query("PRAGMA index_list(t)")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for rows.Next() {
		v := rows.Values()
		found[v[1].Text(EncUTF8)] = true
	}
	rows.Close()
	for _, n := range []string{"ti", "te", "tp"} {
		if !found[n] {
			t.Fatalf("index_list missing %s: %v", n, found)
		}
	}
	rows, err = db.Query("PRAGMA index_xinfo(te)")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() || rows.Values()[1].Int != -2 {
		t.Fatalf("expression index xinfo: %v", rows.Values())
	}
	rows.Close()
	rows, err = db.Query("PRAGMA index_list(t)")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		v := rows.Values()
		if v[1].Text(EncUTF8) == "tp" && v[4].Int != 1 {
			t.Fatalf("partial flag: %v", v)
		}
	}
	rows.Close()

	rows, err = db.Query("PRAGMA table_list")
	if err != nil {
		t.Fatal(err)
	}
	ok := false
	for rows.Next() {
		v := rows.Values()
		if v[1].Text(EncUTF8) == "t" && v[2].Text(EncUTF8) == "table" && v[3].Int == 3 {
			ok = true
		}
	}
	rows.Close()
	if !ok {
		t.Fatal("table_list missing t")
	}
}

func TestPragmaRecursiveTriggersAndPrepare(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pragma3.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA recursive_triggers = on"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("PRAGMA recursive_triggers")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() || rows.Values()[0].Int != 1 {
		t.Fatalf("recursive_triggers: %v", rows.Values())
	}
	rows.Close()
	st, err := db.Prepare("PRAGMA user_version")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := db.Exec("PRAGMA not_a_real_pragma = 1"); err == nil {
		t.Fatal("unknown pragma accepted")
	}
}
