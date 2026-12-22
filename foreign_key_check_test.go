package sqlite

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestForeignKeyCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fkc.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT UNIQUE);
CREATE TABLE c(id INTEGER PRIMARY KEY, pid INT REFERENCES p(id), k TEXT, FOREIGN KEY(k) REFERENCES p(k));
INSERT INTO p VALUES (1,'one');
INSERT INTO c VALUES (1,9,'one'),(2,1,'missing');
`); err != nil {
		t.Fatal(err)
	}
	r, err := db.Query("PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	gotLines := strings.Split(strings.TrimSpace(rowsText(collect(t, r))), "\n")
	sort.Strings(gotLines)
	got := strings.Join(gotLines, "\n")
	wantLines := strings.Split(strings.TrimSpace(runSQLite(t, path, "PRAGMA foreign_key_check;")), "\n")
	sort.Strings(wantLines)
	want := strings.Join(wantLines, "\n")
	if got != want {
		t.Fatalf("foreign_key_check:\ngot:\n%s\nwant:\n%s", got, want)
	}
	r, err = db.Query("PRAGMA foreign_key_check(c)")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Next() {
		t.Fatal("table-scoped foreign_key_check returned no rows")
	}
	r.Close()
}
