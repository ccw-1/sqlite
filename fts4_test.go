package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestFTS3And4Refused covers the policy for the C library's older full text modules.
// Their shadow tables are a different layout (%_segdir, %_segments, %_stat) and the C
// library's fts4 code refuses a file whose shadow tables are the fts5 ones, with "SQL
// logic error" as soon as it opens the schema. Creating such a table here would therefore
// write a file the C library cannot open, so creation is refused. A table the C library
// created still has its rows read, and a match says why it cannot run.
func TestFTS3And4Refused(t *testing.T) {
	for _, module := range []string{"fts3", "fts4"} {
		t.Run(module, func(t *testing.T) {
			db, err := Create(filepath.Join(t.TempDir(), module+".db"), Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			_, err = db.Exec("CREATE VIRTUAL TABLE ft USING " + module + "(title, body)")
			if err == nil {
				t.Fatalf("%s table was created: a file containing one would not open in the C library", module)
			}
			if !strings.Contains(err.Error(), "fts5") {
				t.Fatalf("the refusal does not point at fts5: %v", err)
			}
			// An fts5 table is the answer, and it works.
			if _, err := db.Exec("CREATE VIRTUAL TABLE ok USING fts5(title, body)"); err != nil {
				t.Fatalf("fts5: %v", err)
			}
		})
	}
	// A table the C library created reads its rows here, and a match is refused with a
	// reason rather than a missing-table error.
	path := filepath.Join(t.TempDir(), "c4.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE f4 USING fts4(a);\nINSERT INTO f4 VALUES('alpha beta');\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT count(*) FROM f4")
	if err != nil {
		t.Fatalf("reading the rows of a C fts4 table: %v", err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1" {
		t.Fatalf("rows: %q", got)
	}
	if _, err := db.Query("SELECT count(*) FROM f4 WHERE f4 MATCH 'alpha'"); err == nil {
		t.Fatalf("a match on an fts4 table was accepted")
	} else if !strings.Contains(err.Error(), "fts5") {
		t.Fatalf("the match error does not explain itself: %v", err)
	}
}
