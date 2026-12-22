package sqlite

import (
	"path/filepath"
	"testing"
)

// A numeric literal outside the double range is an infinity or a zero, and an
// integer too large for int64 becomes a real, as in the C library.
func TestLiteralRange(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "l.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ora := filepath.Join(dir, "c.db")
	for _, q := range []string{
		"SELECT 1e999",
		"SELECT typeof(1e999)",
		"SELECT -1e999",
		"SELECT 1e999 > 0, 1e999 = 9e999, -1e999 < 0",
		"SELECT CAST(1e999 AS INTEGER)",
		"SELECT quote(1e999), quote(-1e999)",
		"SELECT CAST(1e999 AS TEXT), printf('%g', 1e999), printf('%f', -1e999)",
		"SELECT 1e-999, typeof(1e-999)",
		"SELECT 9223372036854775807, typeof(9223372036854775807)",
		"SELECT typeof(123456789012345678901234567890)",
		"SELECT typeof(9223372036854775808)",
		"SELECT typeof(-9223372036854775808)",
		"SELECT typeof(-(9223372036854775808))",
		"SELECT typeof(-9223372036854775809)",
		"SELECT -9223372036854775808 + 1, typeof(-9223372036854775808 + 1)",
	} {
		got := rowsTextSQLite(collect(t, mustQuery(t, db, q)))
		want := runSQLite(t, ora, q+";")
		if got != want {
			t.Errorf("%s:\n got %q\nwant %q", q, got, want)
		}
	}
	// The digits of a long real: the 3.48 shell prints fifteen significant
	// digits where 3.54 prints seventeen, so these compare only with 3.54.
	if oracleAtLeast(t, 3, 54) {
		for _, q := range []string{
			"SELECT 123456789012345678901234567890",
			"SELECT 9223372036854775808",
			"SELECT -9223372036854775808, -9223372036854775809",
			"SELECT 1e999 > 0, 1e999 = 9e999",
		} {
			got := rowsTextSQLite(collect(t, mustQuery(t, db, q)))
			want := runSQLite(t, ora, q+";")
			if got != want {
				t.Errorf("%s:\n got %q\nwant %q", q, got, want)
			}
		}
	}
	// The value survives a round trip through a table.
	if _, err := db.Exec("CREATE TABLE f(x REAL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO f VALUES(1e999), (-1e999), (1e-999), (123456789012345678901234567890)"); err != nil {
		t.Fatal(err)
	}
	got := rowsTextSQLite(collect(t, mustQuery(t, db, "SELECT typeof(x), x > 1e308, x = 0 FROM f")))
	want := runSQLite(t, ora, "CREATE TABLE f(x REAL); INSERT INTO f VALUES(1e999), (-1e999), (1e-999), (123456789012345678901234567890); SELECT typeof(x), x > 1e308, x = 0 FROM f;")
	if got != want {
		t.Errorf("stored values:\n got %q\nwant %q", got, want)
	}
}
