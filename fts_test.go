package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestFTS5Basic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fts.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE VIRTUAL TABLE ft USING fts5(title, body)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO ft(title,body) VALUES ('one','the quick brown fox'), ('two','lazy dog sleeps'), ('three','quick brown dogs')"); err != nil {
		t.Fatal(err)
	}
	queries := []struct {
		sql  string
		want string
	}{
		{"SELECT rowid,title FROM ft WHERE ft MATCH 'quick' ORDER BY rowid", "1|one\n3|three"},
		{"SELECT rowid,title FROM ft WHERE ft MATCH 'quick OR lazy' ORDER BY rowid", "1|one\n2|two\n3|three"},
		{"SELECT rowid,title FROM ft WHERE ft MATCH '\"quick brown\"' ORDER BY rowid", "1|one\n3|three"},
		{"SELECT rowid,title FROM ft WHERE ft MATCH 'qu*' ORDER BY rowid", "1|one\n3|three"},
		{"SELECT rowid,title FROM ft WHERE ft MATCH 'quick NOT fox' ORDER BY rowid", "3|three"},
	}
	for _, q := range queries {
		rows, err := db.Query(q.sql)
		if err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != q.want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q.sql, got, q.want)
		}
	}
	if _, err := db.Exec("UPDATE ft SET body='silent fox' WHERE title='one'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM ft WHERE title='three'"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT count(*) FROM ft WHERE ft MATCH 'fox'")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1" {
		t.Fatalf("after update/delete: %q", got)
	}
}
