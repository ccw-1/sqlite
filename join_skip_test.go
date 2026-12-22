package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// A probe that enforces the whole ON clause skips evaluating it, and the seek it
// performs reuses the cursor position of the previous row. Both must give the
// rows the C library gives: NULL keys, duplicate keys, a descending outer order
// (where the seek moves backwards) and an ON with a term the probe does not
// cover.
func TestJoinProbeSkipsCoveredOn(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "j.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := "CREATE TABLE u(k INTEGER PRIMARY KEY, x INT);" +
		"CREATE TABLE v(k INTEGER PRIMARY KEY, x INT);" +
		"CREATE TABLE w(k INT, tag TEXT);" +
		"CREATE INDEX w_k ON w(k);" +
		"INSERT INTO u VALUES(1,10),(2,20),(3,30),(4,40),(5,50);" +
		"INSERT INTO v VALUES(1,100),(2,200),(3,201),(4,400);" +
		"INSERT INTO w VALUES(1,'a'),(2,'b'),(2,'c'),(3,'d'),(NULL,'e');"
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	ora := filepath.Join(dir, "c.db")
	runSQLite(t, ora, setup)
	for _, q := range []string{
		"SELECT u.k, v.x FROM u JOIN v ON v.k = u.k ORDER BY u.k, v.x",
		"SELECT u.k, v.x FROM u JOIN v ON v.k = u.k ORDER BY u.k DESC, v.x",
		"SELECT count(*), sum(v.x) FROM u JOIN v ON v.k = u.k",
		"SELECT u.k, w.tag FROM u JOIN w ON w.k = u.k ORDER BY u.k, w.tag",
		"SELECT u.k, w.tag FROM u LEFT JOIN w ON w.k = u.k ORDER BY u.k, w.tag",
		"SELECT u.k, w.tag FROM u JOIN w ON w.k = u.k AND w.tag > 'a' ORDER BY u.k, w.tag",
		"SELECT u.k, v.x FROM u, v WHERE v.k = u.k ORDER BY u.k, v.x",
		"SELECT count(*) FROM u JOIN v ON v.k = u.k WHERE v.x > 150",
		"SELECT u.k, v.x FROM u JOIN v ON v.k = u.k WHERE u.k IN (2, 4) ORDER BY v.x",
		"SELECT a.k, b.k FROM u AS a JOIN u AS b ON b.k = a.k + 1 ORDER BY a.k",
	} {
		got := strings.TrimSpace(queryText(t, db, q))
		want := strings.TrimSpace(runSQLite(t, ora, q+";"))
		if got != want {
			t.Errorf("%s:\n got %q\nwant %q", q, got, want)
		}
	}
}
