package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestPragmaSetterRowsMatchOracle requires a PRAGMA that sets a value to return the same shape as the C
// library: no rows, except for the few setters that report the value they set. Each case is
// compared with the oracle, so the list cannot drift.
func TestPragmaSetterRowsMatchOracle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ps.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cases := []string{
		"cache_size=-1000", "page_size=4096", "user_version=7", "application_id=9",
		"auto_vacuum=0", "recursive_triggers=1", "query_only=0", "trusted_schema=1",
		"count_changes=0", "full_column_names=1", "short_column_names=1",
		"reverse_unordered_selects=1", "cell_size_check=1", "checkpoint_fullfsync=1",
		"fullfsync=1", "empty_result_callbacks=1", "default_cache_size=-1000",
		"case_sensitive_like=1", "defer_foreign_keys=1", "ignore_check_constraints=1",
		"legacy_alter_table=1", "read_uncommitted=1", "mmap_size=0", "cache_spill=100",
		"temp_store=1", "synchronous=1", "foreign_keys=1", "automatic_index=0",
		// These report the value they set, in both engines.
		"busy_timeout=10", "journal_size_limit=1000", "soft_heap_limit=100000", "analysis_limit=100",
	}
	for _, c := range cases {
		q := "PRAGMA " + c
		oracle := strings.TrimSpace(runSQLite(t, path, q+";"))
		rows, err := db.Query(q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
			continue
		}
		got := strings.TrimSpace(rowsTextSQLite(collect(t, rows)))
		if got != oracle {
			t.Errorf("%s: ours %q, C %q", q, got, oracle)
		}
	}
}

// TestPageSizePragma requires PRAGMA page_size to behave as the C library's does: it applies
// to an empty database, and it is ignored without an error once the database has content or
// when the size is outside the library's range.
func TestPageSizePragma(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ps.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "PRAGMA page_size=1024")
	if got := trimRows(queryText(t, db, "PRAGMA page_size")); got != "1024" {
		t.Fatalf("page_size after setting it on an empty database = %q", got)
	}
	mustExecT(t, db, "CREATE TABLE t(a)")
	mustExecT(t, db, "INSERT INTO t VALUES(1)")
	// A database with content keeps its page size, silently.
	mustExecT(t, db, "PRAGMA page_size=8192")
	if got := trimRows(queryText(t, db, "PRAGMA page_size")); got != "1024" {
		t.Fatalf("page_size changed on a database with content: %q", got)
	}
	// An invalid size is ignored without an error.
	mustExecT(t, db, "PRAGMA page_size=100")
	mustExecT(t, db, "PRAGMA page_size=3000")
	if got := trimRows(queryText(t, db, "PRAGMA page_size")); got != "1024" {
		t.Fatalf("an invalid page size changed the file: %q", got)
	}
	db.Close()
	// The C library reads the file, and sees the page size this engine applied.
	if got := runSQLite(t, path, "PRAGMA page_size;\nSELECT count(*) FROM t;\nPRAGMA integrity_check;\n"); got != "1024\n1\nok\n" {
		t.Fatalf("C answered %q", got)
	}
}
