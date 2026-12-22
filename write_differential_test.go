package sqlite

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The two engines take turns writing the same file, each round running one mutation
// with this engine and the same statement with the C shell, then comparing a
// canonical dump. This exercises the b-tree and index maintenance as a
// differential test rather than only through the format checks.
func TestWriteDifferential(t *testing.T) {
	t.Parallel()
	rounds := 60
	if v := os.Getenv("WRITE_ROUNDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			rounds = n
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "w.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	setup := "CREATE TABLE IF NOT EXISTS t(a INTEGER PRIMARY KEY, b INT, c TEXT);" +
		"CREATE INDEX IF NOT EXISTS tb ON t(b);" +
		"CREATE INDEX IF NOT EXISTS tc ON t(c);" +
		"CREATE TABLE IF NOT EXISTS w(k TEXT PRIMARY KEY, v INT, r REAL) WITHOUT ROWID;" +
		"CREATE INDEX IF NOT EXISTS wv ON w(v);" +
		"CREATE TABLE IF NOT EXISTS uniq(u INT UNIQUE, s TEXT);" +
		"CREATE TABLE IF NOT EXISTS log(id INTEGER PRIMARY KEY, v INT);" +
		"CREATE TRIGGER IF NOT EXISTS tv AFTER INSERT ON t BEGIN INSERT INTO log(v) VALUES(new.b); END;"
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	db.Close()
	runSQLite(t, path, setup)
	probes := []string{
		"SELECT a, b, c FROM t ORDER BY a",
		"SELECT b, a FROM t WHERE b IS NOT NULL ORDER BY b, a",
		"SELECT id, v FROM log ORDER BY id",
		"SELECT count(*), sum(b), sum(length(c)) FROM t",
		"SELECT k, v, r FROM w ORDER BY k",
		"SELECT v, k FROM w WHERE v IS NOT NULL ORDER BY v, k",
		"SELECT u, s FROM uniq ORDER BY u",
		"PRAGMA integrity_check",
	}
	probe := func() ([]string, error) {
		d, err := Open(path)
		if err != nil {
			return nil, err
		}
		defer d.Close()
		out := make([]string, 0, len(probes))
		for _, q := range probes {
			rows, err := d.Query(q)
			if err != nil {
				return nil, err
			}
			out = append(out, strings.TrimSpace(rowsTextSQLite(collect(t, rows))))
		}
		return out, nil
	}
	r := &sqlRand{s: 7}
	// The two engines take turns writing, so a statement is never applied twice
	// and each write is read back by the other engine.
	for i := 0; i < rounds; i++ {
		stmt := randomMutation(r, i)
		if i%2 == 0 {
			d, err := Open(path)
			if err != nil {
				t.Fatalf("round %d open: %v", i, err)
			}
			_, err = d.Exec(stmt)
			if err := d.Close(); err != nil {
				t.Fatalf("round %d close: %v", i, err)
			}
			if err != nil {
				t.Fatalf("round %d (ours): %s: %v", i, stmt, err)
			}
		} else {
			if _, err := runSQLiteOrError(t, path, stmt+";"); err != "" {
				t.Fatalf("round %d (C): %s: %s", i, stmt, err)
			}
		}
		got, err := probe()
		if err != nil {
			t.Fatalf("round %d probe: %v", i, err)
		}
		for k, q := range probes {
			want := strings.TrimSpace(runSQLite(t, path, q+";"))
			if got[k] != want {
				t.Fatalf("round %d after %s, %s:\nours:\n%s\nC:\n%s", i, stmt, q, got[k], want)
			}
		}
	}
}

func mustOpen(t *testing.T, path string) *DB {
	t.Helper()
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, d)
	return d
}

// randomMutation builds a statement both engines accept against the schema above.
// Every statement is valid in the C shell that pok56 provides too, so the suite
// runs there as well.
func randomMutation(r *sqlRand, i int) string {
	switch r.intn(15) {
	case 0:
		return fmt.Sprintf("INSERT INTO t VALUES(%d, %d, '%s')", 900000+i, r.intn(20)-5, r.pick("alpha", "beta", "gamma"))
	case 1:
		return fmt.Sprintf("INSERT INTO log(v) VALUES(%d)", r.intn(20)-5)
	case 2:
		return fmt.Sprintf("UPDATE t SET b = %d WHERE a %% 3 = %d", r.intn(10), i%3)
	case 3:
		return fmt.Sprintf("DELETE FROM t WHERE a %% 7 = %d", i%7)
	case 4:
		return fmt.Sprintf("UPDATE t SET c = '%s' WHERE b IS NOT NULL AND b > %d", r.pick("beta", "delta"), r.intn(5))
	case 5:
		return fmt.Sprintf("INSERT OR REPLACE INTO t(a, b, c) VALUES(%d, %d, '%s')", 900000+i, r.intn(9)-4, r.pick("alpha", "gamma"))
	case 6:
		return fmt.Sprintf("INSERT INTO t(a, b, c) VALUES(%d, %d, '%s') ON CONFLICT(a) DO UPDATE SET b = excluded.b + 1", 900000+i, r.intn(9)-4, r.pick("beta", "delta"))
	case 7:
		return fmt.Sprintf("INSERT INTO t(a, b, c) VALUES(%d, %d, 'x'), (%d, %d, 'y')", 900000+i, i, 950000+i, -i)
	case 8:
		return fmt.Sprintf("INSERT OR REPLACE INTO w VALUES('%s', %d, %d.5)", r.pick("ka", "kb", "kc", "kd"), i%9, i%7)
	case 9:
		return fmt.Sprintf("UPDATE w SET v = %d WHERE k = '%s'", i%11, r.pick("ka", "kb", "kc", "kd"))
	case 10:
		return fmt.Sprintf("DELETE FROM w WHERE k = '%s'", r.pick("ka", "kb", "ke"))
	case 11:
		return fmt.Sprintf("INSERT INTO uniq(u, s) VALUES(%d, '%s') ON CONFLICT(u) DO UPDATE SET s = excluded.s", i%6, r.pick("p", "q"))
	case 13:
		// Emptying a table lets the next row claim the lowest rowid again, which
		// both engines must agree about.
		return "DELETE FROM log"
	default:
		return "DELETE FROM w"
	}
}
