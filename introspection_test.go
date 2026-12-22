package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestFunctionListNamesRequireFunctions requires function_list to name the
// functions that work, so a client probing for one does not conclude it is
// missing, and to report the arity a caller needs.
func TestFunctionListNamesRequireFunctions(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "fl.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Each name is called here, so the list and the engine cannot drift apart.
	calls := map[string]string{
		"->":                        `SELECT '{"a":1}' -> '$.a'`,
		"->>":                       `SELECT '{"a":1}' ->> '$.a'`,
		"octet_length":              `SELECT octet_length('abc')`,
		"if":                        `SELECT if(1,2,3)`,
		"json_error_position":       `SELECT json_error_position('{}')`,
		"sqlite_compileoption_get":  `SELECT sqlite_compileoption_get(0)`,
		"sqlite_compileoption_used": `SELECT sqlite_compileoption_used('ENABLE_FTS5')`,
		"current_date":              `SELECT current_date`,
		"current_time":              `SELECT current_time`,
		"current_timestamp":         `SELECT current_timestamp`,
		"fts5_source_id":            `SELECT fts5_source_id()`,
		"rtreecheck":                `SELECT rtreecheck('r')`,
		"substr":                    `SELECT substr('abc',2)`,
		"trim":                      `SELECT trim(' a ')`,
		"random":                    `SELECT random()`,
	}
	mustExecT(t, db, "CREATE VIRTUAL TABLE r USING rtree(id, x1, x2)")
	rows, err := db.Query("PRAGMA function_list")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]int{}
	duplicates := 0
	for rows.Next() {
		v := rows.Values()
		key := strings.ToLower(v[0].Text(EncUTF8))
		if _, seen := listed[key]; seen {
			duplicates++
		}
		if v[4].Kind == KindInt {
			listed[key] = int(v[4].Int)
		}
	}
	rows.Close()
	for name, call := range calls {
		if _, ok := listed[name]; !ok {
			t.Errorf("function_list does not name %q", name)
		}
		if _, err := db.Query(call); err != nil {
			t.Errorf("%q is listed but fails: %v", name, err)
		}
	}
	// Arity: exact where it is fixed, -(minimum+1) where it is variadic.
	for name, want := range map[string]int{
		"substr": -3, "trim": -2, "random": 0, "if": 3, "octet_length": 1,
		"rtreecheck": 1, "fts5_source_id": 0,
	} {
		if got := listed[name]; got != want {
			t.Errorf("narg of %q = %d, want %d", name, got, want)
		}
	}
	// A name appears once.
	if duplicates != 0 {
		t.Errorf("function_list repeats %d names", duplicates)
	}
}

// TestLoadExtensionRefused requires a clear refusal instead of an unknown
// function, which is what the C library says when extension loading is compiled
// out.
func TestLoadExtensionRefused(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "le.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Query("SELECT load_extension('x')")
	if err == nil {
		t.Fatal("load_extension was accepted")
	}
	if !strings.Contains(err.Error(), "not authorized") {
		t.Errorf("error = %v, want a not-authorized refusal", err)
	}
}

// TestFTS5SourceID requires the fts5 module to report a build id, which a client
// uses to tell one fts5 from another.
func TestFTS5SourceID(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "fsi.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got := trimRows(queryText(t, db, "SELECT fts5_source_id() = sqlite_source_id()"))
	if got != "1" {
		t.Errorf("fts5_source_id does not match sqlite_source_id: %q", got)
	}
}
