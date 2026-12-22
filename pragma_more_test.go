package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMorePragmas(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "pragmas.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA secure_delete=ON"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA trusted_schema=OFF"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA wal_autocheckpoint=7"); err != nil {
		t.Fatal(err)
	}
	check := func(q, want string) {
		t.Helper()
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got != want {
			t.Fatalf("%s: got %q want %q", q, got, want)
		}
	}
	check("PRAGMA auto_vacuum", "2")
	check("PRAGMA secure_delete", "1")
	check("PRAGMA trusted_schema", "0")
	check("PRAGMA wal_autocheckpoint", "7")
	check("PRAGMA data_version", "1")
	if rows, err := db.Query("PRAGMA function_list"); err != nil {
		t.Fatal(err)
	} else {
		if !strings.Contains(rowsText(collect(t, rows)), "jsonb") {
			t.Fatal("function_list misses jsonb")
		}
	}
	if rows, err := db.Query("PRAGMA module_list"); err != nil {
		t.Fatal(err)
	} else if !strings.Contains(rowsText(collect(t, rows)), "json_each") {
		t.Fatal("module_list misses json_each")
	}
	if rows, err := db.Query("PRAGMA compile_options"); err != nil {
		t.Fatal(err)
	} else if !strings.Contains(rowsText(collect(t, rows)), "ENABLE_JSON1") {
		t.Fatal("compile_options misses ENABLE_JSON1")
	}
	if rows, err := db.Query("PRAGMA pragma_list"); err != nil {
		t.Fatal(err)
	} else if !strings.Contains(rowsText(collect(t, rows)), "query_only") {
		t.Fatal("pragma_list misses query_only")
	}
	check("PRAGMA collation_list", "0|decimal\n1|BINARY\n2|NOCASE\n3|RTRIM\n4|uint")

	if _, err := db.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1)"); err == nil {
		t.Fatal("write with query_only accepted")
	}
	if _, err := db.Exec("CREATE TABLE u(x INT)"); err == nil {
		t.Fatal("DDL with query_only accepted")
	}
	if _, err := db.Query("SELECT * FROM t"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA query_only=OFF"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
}
