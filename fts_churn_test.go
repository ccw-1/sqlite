package sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// A full text table under mixed inserts, deletes and updates has to stay readable by the
// C library at every step, whichever path maintained the index: the append, the segment
// merge, or the rebuild that a delete still forces.
func TestFTSChurnDifferential(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "churn.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	mustExecT(t, db, "CREATE VIRTUAL TABLE ft USING fts5(title, body)")
	words := []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta"}
	// A small deterministic generator, so a failure names the step that produced it.
	seed := uint64(0x9E3779B97F4A7C15)
	next := func(n int) int {
		seed = seed*6364136223846793005 + 1442695040888963407
		return int((seed >> 33) % uint64(n))
	}
	mustExecT(t, db, "CREATE TABLE ids(n INTEGER PRIMARY KEY AUTOINCREMENT, live INT)")
	insert := func(i int) error {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		res, err := tx.ExecArgs("INSERT INTO ids(live) VALUES(1)")
		if err != nil {
			tx.Rollback()
			return err
		}
		id := res.LastInsertRowid
		body := fmt.Sprintf("%s %s %s doc%d", words[next(len(words))], words[next(len(words))], words[next(len(words))], i)
		if _, err := tx.ExecArgs("INSERT INTO ft(rowid, title, body) VALUES(?,?,?)", id, fmt.Sprintf("title %d", i), body); err != nil {
			tx.Rollback()
			return err
		}
		return tx.Commit()
	}
	for i := 0; i < 120; i++ {
		if err := insert(i); err != nil {
			t.Fatal(err)
		}
	}
	probe := func(step int) {
		var queries []string
		queries = append(queries, "SELECT count(*) FROM ft")
		for _, w := range []string{"alpha", "beta", "theta"} {
			queries = append(queries, "SELECT count(*) FROM ft WHERE ft MATCH '"+w+"'")
		}
		queries = append(queries, "SELECT count(*) FROM ft WHERE ft MATCH 'alpha AND beta'")
		queries = append(queries, `SELECT count(*) FROM ft WHERE ft MATCH '"alpha beta"'`)
		queries = append(queries, "PRAGMA integrity_check")
		var want, got []string
		for _, q := range queries {
			want = append(want, trimRows(queryText(t, db, q)))
		}
		got = strings.Split(strings.TrimRight(runSQLite(t, path, strings.Join(queries, ";\n")+";\n"), "\n"), "\n")
		if len(got) != len(want) {
			t.Fatalf("step %d: C answered %d lines for %d queries: %v", step, len(got), len(want), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("step %d query %d (%s): C %q, engine %q", step, i, queries[i], got[i], want[i])
			}
		}
	}
	probe(0)
	for step := 1; step <= 90; step++ {
		switch next(3) {
		case 0: // insert
			if err := insert(1000 + step); err != nil {
				t.Fatalf("step %d insert: %v", step, err)
			}
		case 1: // delete a live document
			var id int64
			if got := trimRows(queryText(t, db, "SELECT n FROM ids WHERE live=1 ORDER BY n LIMIT 1")); got != "" {
				if _, err := fmt.Sscan(got, &id); err != nil {
					t.Fatalf("step %d: id %q: %v", step, got, err)
				}
				if _, err := db.Exec(fmt.Sprintf("DELETE FROM ft WHERE rowid = %d", id)); err != nil {
					t.Fatalf("step %d delete: %v", step, err)
				}
				if _, err := db.Exec(fmt.Sprintf("UPDATE ids SET live=0 WHERE n = %d", id)); err != nil {
					t.Fatalf("step %d: %v", step, err)
				}
			}
		case 2: // update a live document
			var id int64
			if got := trimRows(queryText(t, db, "SELECT n FROM ids WHERE live=1 ORDER BY n DESC LIMIT 1")); got != "" {
				if _, err := fmt.Sscan(got, &id); err != nil {
					t.Fatalf("step %d: id %q: %v", step, got, err)
				}
				body := fmt.Sprintf("%s changed%d", words[next(len(words))], step)
				if _, err := db.ExecArgs("UPDATE ft SET body=? WHERE rowid=?", body, id); err != nil {
					t.Fatalf("step %d update: %v", step, err)
				}
			}
		}
		if step%10 == 0 {
			probe(step)
		}
	}
	// A bulk delete and a rebuild keep the file C-readable.
	if _, err := db.Exec("DELETE FROM ft WHERE rowid < 40"); err != nil {
		t.Fatal(err)
	}
	probe(91)
}
