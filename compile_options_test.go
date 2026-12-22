package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCompileOptionsAndModules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "co.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("PRAGMA compile_options")
	if err != nil {
		t.Fatal(err)
	}
	var opts []string
	for rows.Next() {
		opts = append(opts, rows.Values()[0].Text(EncUTF8))
	}
	// Every feature the engine really has must be reported, because a client uses
	// these options to decide whether it may create an fts5 or r-tree table.
	for _, want := range []string{"DEFAULT_PAGE_SIZE=4096", "ENABLE_DBPAGE_VTAB", "ENABLE_DBSTAT_VTAB", "ENABLE_JSON1", "ENABLE_ZIPFILE", "THREADSAFE=1",
		"ENABLE_FTS3", "ENABLE_FTS4", "ENABLE_FTS5", "ENABLE_RTREE", "ENABLE_SOUNDEX", "ENABLE_PERCENTILE"} {
		found := false
		for _, opt := range opts {
			if opt == want {
				found = true
			}
		}
		if !found {
			t.Errorf("compile_options missing %q: %v", want, opts)
		}
	}
	queries := []string{
		"SELECT sqlite_compileoption_used('ENABLE_JSON1'), sqlite_compileoption_used('DEFAULT_CACHE_SIZE'), sqlite_compileoption_used('NOPE')",
		"SELECT sqlite_compileoption_used('ENABLE_FTS5'), sqlite_compileoption_used('SQLITE_ENABLE_RTREE'), sqlite_compileoption_used('ENABLE_FTS4')",
		"SELECT sqlite_compileoption_get(0), sqlite_compileoption_get(99999)",
		"SELECT name FROM pragma_module_list ORDER BY name",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		var want string
		switch q {
		case queries[0]:
			want = "1|1|0"
		case queries[1]:
			want = "1|1|1"
		case queries[2]:
			want = compileOptionList[0] + "|"
		default:
			want = "bytecode\ncompletion\ndbstat\nfsdir\nfts3\nfts3tokenize\nfts4\nfts4aux\nfts5\nfts5vocab\ngenerate_series\njson_each\njson_tree\nrtree\nrtree_i32\nsqlite_dbpage\nsqlite_stmt\ntables_used\nzipfile"
		}
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
