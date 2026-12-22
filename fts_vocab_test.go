package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// The vocabulary of a full text table, in its three modes. The expected rows are
// what the C library answers for the same setup.
func TestFTS5Vocab(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "v.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := []string{
		"CREATE VIRTUAL TABLE ft USING fts5(title, body)",
		"INSERT INTO ft VALUES('one two','three one'),('two','one one three')",
		"CREATE VIRTUAL TABLE vr USING fts5vocab(ft, row)",
		"CREATE VIRTUAL TABLE vc USING fts5vocab(ft, col)",
		"CREATE VIRTUAL TABLE vi USING fts5vocab(ft, instance)",
	}
	for _, q := range setup {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, tc := range []struct{ sql, want string }{
		{"SELECT term, doc, cnt FROM vr ORDER BY term", "one|2|4\nthree|2|2\ntwo|2|2"},
		{"SELECT term, col, doc, cnt FROM vc ORDER BY term, col", "one|body|2|3\none|title|1|1\nthree|body|2|2\ntwo|title|2|2"},
		{"SELECT term, doc, col, offset FROM vi ORDER BY term, doc, col, offset",
			"one|1|body|1\none|1|title|0\none|2|body|0\none|2|body|1\nthree|1|body|0\nthree|2|body|2\ntwo|1|title|1\ntwo|2|title|0"},
	} {
		if got := strings.TrimSpace(rowsText(collect(t, mustQuery(t, db, tc.sql)))); got != tc.want {
			t.Fatalf("%s:\n got %q\nwant %q", tc.sql, got, tc.want)
		}
	}
	// The vocabulary is read only, with the C library's message.
	for _, q := range []string{
		"INSERT INTO vr VALUES('x', 1, 1)",
		"DELETE FROM vr",
		"UPDATE vr SET cnt = 0",
	} {
		if _, err := db.Exec(q); err == nil || !strings.Contains(err.Error(), "may not be modified") {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Its columns are visible to table_info, and the module is listed.
	if got := strings.TrimSpace(rowsText(collect(t, mustQuery(t, db, "SELECT name FROM pragma_table_info('vi')")))); got != "term\ndoc\ncol\noffset" {
		t.Fatalf("table_info: %q", got)
	}
	if got := strings.TrimSpace(rowsText(collect(t, mustQuery(t, db, "SELECT count(*) FROM pragma_module_list WHERE name = 'fts5vocab'")))); got != "1" {
		t.Fatalf("module_list: %q", got)
	}
	// An unknown mode and a missing target are refused at creation.
	for _, q := range []string{
		"CREATE VIRTUAL TABLE bad USING fts5vocab(ft, nope)",
		"CREATE VIRTUAL TABLE bad USING fts5vocab(missing, row)",
	} {
		if _, err := db.Exec(q); err == nil {
			t.Fatalf("%s accepted", q)
		}
	}
	// After a reload the columns come from the module again.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(filepath.Join(db.path))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if got := strings.TrimSpace(rowsText(collect(t, mustQuery(t, db2, "SELECT term FROM vr ORDER BY term LIMIT 2")))); got != "one\nthree" {
		t.Fatalf("after reload: %q", got)
	}
}
