package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMiscScalarFunctions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "misc.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(x TEXT)"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT likely(1), unlikely(0), likelihood(5,0.1) FROM t",
		"SELECT glob('a*','abc'), glob('a*','xbc'), like('A%','abc'), like('A%','xbc') FROM t",
		"SELECT sqlite_version(), sqlite_compileoption_used('ENABLE_JSON1'), sqlite_compileoption_get(0) FROM t",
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
	rows, err := db.Query("SELECT soundex('Robert'), soundex('Rupert'), soundex('')")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "R163|R163|?000" {
		t.Fatalf("soundex %q", got)
	}
}
