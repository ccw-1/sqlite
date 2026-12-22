package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateFrom(t *testing.T) {
	path := filepath.Join(t.TempDir(), "updatefrom.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT); CREATE TABLE u(id INT, v TEXT); INSERT INTO t VALUES (1,'a'),(2,'b'); INSERT INTO u VALUES (2,'B'),(1,'A')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET v = u.v FROM u WHERE u.id = t.id"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET v = CASE WHEN u.id = 1 THEN 'ONE' ELSE t.v END FROM u WHERE u.id = t.id"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT id,v FROM t ORDER BY id;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|ONE") || !strings.Contains(out, "2|B") {
		t.Fatalf("update from:\n%s", out)
	}
}
