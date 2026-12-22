package sqlite

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// interopSetup creates the schema with the C library, so no object carries the
// marker this engine writes at CREATE. Then the two engines take turns writing to
// the same file and each round is read back by both. This is the shape that found
// the full text marker bug: everything here was readable but not writable.
const interopSetup = `CREATE TABLE t(a INTEGER PRIMARY KEY, b INT, c TEXT);
CREATE INDEX tb ON t(b);
INSERT INTO t VALUES(1, 10, 'first'), (2, 20, 'second');
CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID;
INSERT INTO w VALUES('a', 1), ('b', 2);
CREATE VIRTUAL TABLE ft USING fts5(title, body);
INSERT INTO ft VALUES('t1', 'alpha one two'), ('t2', 'beta alpha three');
CREATE VIRTUAL TABLE por USING fts5(body, tokenize='porter');
INSERT INTO por VALUES('running runner'), ('walking walked');
CREATE VIRTUAL TABLE r USING rtree(id, x1, x2, y1, y2);
INSERT INTO r VALUES(1, 0, 1, 0, 1), (2, 10, 11, 10, 11);
CREATE VIRTUAL TABLE ri USING rtree_i32(id, a, b);
INSERT INTO ri VALUES(1, -5, 5);
CREATE TABLE docs(id INTEGER PRIMARY KEY, txt TEXT);
INSERT INTO docs VALUES(1, 'red green'), (2, 'green blue');
CREATE VIRTUAL TABLE ext USING fts5(txt, content='docs', content_rowid='id');
INSERT INTO ext(ext) VALUES('rebuild');
CREATE VIRTUAL TABLE cl USING fts5(body, content='');
INSERT INTO cl(rowid, body) VALUES(1, 'alpha beta'), (2, 'gamma alpha');
`

// interopProbes are the queries both engines must agree on after every round.
var interopProbes = []string{
	"SELECT a, b, c FROM t ORDER BY a",
	"SELECT k, v FROM w ORDER BY k",
	"SELECT count(*), sum(length(body)) FROM ft",
	"SELECT count(*) FROM ft WHERE ft MATCH 'alpha'",
	"SELECT count(*) FROM por WHERE por MATCH 'run'",
	"SELECT id, x1, y1 FROM r ORDER BY id",
	"SELECT id, a FROM ri ORDER BY id",
	"SELECT count(*) FROM ext WHERE ext MATCH 'green'",
	"SELECT count(*) FROM cl WHERE cl MATCH 'alpha'",
}

// interopMutation returns the next statement of the workload. Every statement is
// valid for both engines whatever earlier rounds did: inserts carry a fresh key,
// deletes and updates name a row that exists by construction.
func interopMutation(r *sqlRand, round int) string {
	fresh := 1000 + round
	switch r.intn(18) {
	case 0:
		return fmt.Sprintf("INSERT INTO ft VALUES('i%d', 'gamma%d alpha')", fresh, fresh)
	case 1:
		return "DELETE FROM ft WHERE rowid = (SELECT min(rowid) FROM ft)"
	case 2:
		return fmt.Sprintf("UPDATE ft SET body = 'delta%d epsilon' WHERE rowid = (SELECT min(rowid) FROM ft)", fresh)
	case 3:
		return fmt.Sprintf("INSERT INTO por VALUES('running%d walks')", fresh)
	case 4:
		return fmt.Sprintf("INSERT INTO r VALUES(%d, %d, %d, %d, %d)", 100+round, round, round+1, round, round+1)
	case 5:
		return "DELETE FROM r WHERE id = (SELECT min(id) FROM r)"
	case 6:
		return fmt.Sprintf("INSERT INTO ri VALUES(%d, %d, %d)", 100+round, -round, round)
	case 7:
		return fmt.Sprintf("INSERT INTO t VALUES(%d, %d, 'c%d')", fresh, round%50, fresh)
	case 8:
		return "DELETE FROM t WHERE a = (SELECT min(a) FROM t)"
	case 9:
		return "UPDATE t SET b = b + 1 WHERE a = (SELECT min(a) FROM t)"
	case 10:
		return fmt.Sprintf("INSERT INTO w VALUES('k%d', %d)", fresh, fresh)
	case 11:
		return "DELETE FROM w WHERE k = (SELECT min(k) FROM w)"
	case 12:
		// Replace reuses the rowid of an existing document, which an index has to
		// treat as a delete followed by an insert.
		return fmt.Sprintf("INSERT OR REPLACE INTO ft(rowid, title, body) VALUES(%d, 'r%d', 'zeta alpha')",
			1+round%3, fresh)
	case 13:
		return "DELETE FROM ft WHERE rowid < (SELECT max(rowid) FROM ft) - 0 AND rowid % 3 = 0"
	case 14:
		return "INSERT OR REPLACE INTO w VALUES('a', (SELECT v FROM w WHERE k='a') + 1)"
	case 15:
		return fmt.Sprintf("INSERT OR IGNORE INTO w VALUES('a', %d)", fresh)
	case 16:
		return "INSERT INTO ft(ft) VALUES('optimize')"
	default:
		return "INSERT INTO por VALUES('jumping%d jumped' || char(32) || 'runner')"
	}
}

// TestInteropWriteDifferential has the two engines write the same file in turn and
// requires identical probe answers after every round, then a clean integrity check
// from both.
func TestInteropWriteDifferential(t *testing.T) {
	t.Parallel()
	rounds, seeds := 16, 2
	if v := os.Getenv("INTEROP_ROUNDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			rounds = n
		}
	}
	if v := os.Getenv("INTEROP_SEEDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			seeds = n
		}
	}
	// Two layout regimes: the default rollback-journal file and a write-ahead log
	// with 512-byte pages, which changes every page boundary the index packs
	// against.
	variants := []struct {
		name string
		pre  []string
	}{
		{"default", nil},
		{"wal512", []string{"PRAGMA page_size=512", "PRAGMA journal_mode=WAL"}},
	}
	for seed := 1; seed <= seeds; seed++ {
		for _, v := range variants {
			runInteropVariant(t, seed, rounds, v.name, v.pre...)
		}
	}
}

func runInteropVariant(t *testing.T, seed, rounds int, name string, pre ...string) {
	{
		path := filepath.Join(t.TempDir(), fmt.Sprintf("interop-%s-%d.db", name, seed))
		for _, p := range pre {
			runSQLite(t, path, p+";\n")
		}
		runSQLite(t, path, interopSetup)
		r := &sqlRand{s: uint64(seed)*7919 + 11}
		for i := 0; i < rounds; i++ {
			stmt := interopMutation(r, i)
			if i%2 == 0 {
				db, err := Open(path)
				if err != nil {
					t.Fatalf("seed %d round %d open: %v", seed, i, err)
				}
				// One commit per round on both sides; waiting for the disk is not what the
				// test compares, and a commit on the z/OS host costs 70 to 150 ms.
				noSync(t, db)
				_, execErr := db.Exec(stmt)
				closeErr := db.Close()
				if execErr != nil {
					t.Fatalf("seed %d round %d (ours) %s: %v", seed, i, stmt, execErr)
				}
				if closeErr != nil {
					t.Fatalf("seed %d round %d close: %v", seed, i, closeErr)
				}
			} else if _, errText := runSQLiteOrError(t, path, stmt+";\n"); errText != "" {
				t.Fatalf("seed %d round %d (C) %s: %s", seed, i, stmt, errText)
			}
			db, err := Open(path)
			if err != nil {
				t.Fatalf("seed %d round %d reopen: %v", seed, i, err)
			}
			noSync(t, db)
			for _, q := range interopProbes {
				got := strings.TrimSpace(rowsTextSQLite(collect(t, mustQuery(t, db, q))))
				want := strings.TrimSpace(runSQLite(t, path, q+";"))
				if got != want {
					db.Close()
					t.Fatalf("seed %d round %d after %s\n%s\nours:\n%s\nC:\n%s", seed, i, stmt, q, got, want)
				}
			}
			if i%4 == 3 {
				for _, q := range []string{"PRAGMA integrity_check", "SELECT count(*) FROM sqlite_master"} {
					got := strings.TrimSpace(rowsTextSQLite(collect(t, mustQuery(t, db, q))))
					want := strings.TrimSpace(runSQLite(t, path, q+";"))
					if got != want {
						db.Close()
						t.Fatalf("seed %d round %d %s: ours %q, C %q", seed, i, q, got, want)
					}
				}
			}
			db.Close()
		}
	}
}
