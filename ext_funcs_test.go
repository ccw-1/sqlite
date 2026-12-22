package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestExtensionFunctions(t *testing.T) {
	if !oracleAtLeast(t, 3, 54) {
		t.Skip("oracle lacks the extension functions")
	}
	path := filepath.Join(t.TempDir(), "ext.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT quote(base64('aGVsbG8=')), quote(base64('aGVsbG8')), quote(base64('!!!!')), typeof(base64('aGVsbG8='))`,
		`SELECT quote(base64(x'4142')), typeof(base64(x'4142'))`,
		`SELECT quote(base85('hello')), quote(base85(x'68656c6c6f'))`,
		`SELECT is_base85('hello'), is_base85('!!!!!'), is_base85('a b'), is_base85('')`,
		`SELECT regexp('^a','abc'), regexp('^A','abc'), regexpi('^A','abc'), 'abc' regexp '^a'`,
		`SELECT quote(sha1('abc')), quote(sha1b('abc')), quote(sha3('abc'))`,
		`SELECT hex(sha3('abc',224)), hex(sha3('abc',256)), hex(sha3('abc',384)), hex(sha3('abc',512))`,
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
