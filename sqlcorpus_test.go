package sqlite

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// runSQLiteCmdOrError runs sql on the C shell and reports whether the shell refused it, in
// which case the first result is the shell's message.
func runSQLiteCmdOrError(t *testing.T, db, sql string, pre ...string) (string, bool) {
	t.Helper()
	args := []string{"-batch", "-noheader"}
	for _, p := range pre {
		args = append(args, "-cmd", p)
	}
	args = append(args, db)
	cmd := exec.Command(sqliteCLI(t), args...)
	cmd.Stdin = strings.NewReader(sql)
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), "no such module: fts5") {
		t.Skip("the sqlite3 CLI has no FTS5; set SQLITE3 to a shell built with -DSQLITE_ENABLE_FTS5")
	}
	return string(out), err != nil
}

// TestSQLCorpus runs testdata/sql/corpus.sql one statement at a time on this
// engine and on the C shell, in the same order, and compares every result. A
// case marked KNOWN is skipped and must be listed in the test's log so the
// difference stays visible.
func TestSQLCorpus(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("testdata", "sql", "corpus.sql"))
	if err != nil {
		t.Fatal(err)
	}
	type corpusCase struct {
		sql        string
		known      bool
		minVersion [3]int
	}
	var cases []corpusCase
	for _, block := range strings.Split(string(raw), "-- CASE") {
		block = strings.TrimSpace(block)
		// Drop the leading comment header of the file.
		for strings.HasPrefix(block, "--") {
			if i := strings.IndexByte(block, '\n'); i >= 0 {
				block = strings.TrimSpace(block[i+1:])
			} else {
				block = ""
			}
		}
		if block == "" {
			continue
		}
		known := strings.HasPrefix(block, "KNOWN")
		if known {
			block = strings.TrimSpace(strings.TrimPrefix(block, "KNOWN"))
		}
		var minVersion [3]int
		if strings.HasPrefix(block, "SINCE ") {
			rest := strings.TrimSpace(strings.TrimPrefix(block, "SINCE "))
			fields := strings.Fields(rest)
			if len(fields) > 1 {
				ver := strings.Split(fields[0], ".")
				for i := 0; i < len(ver) && i < 3; i++ {
					minVersion[i], _ = strconv.Atoi(ver[i])
				}
				block = strings.Join(fields[1:], " ")
			}
		}
		cases = append(cases, corpusCase{sql: block, known: known, minVersion: minVersion})
	}

	ourPath := filepath.Join(t.TempDir(), "ours.db")
	db, err := Create(ourPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	defer db.Close()
	oraPath := filepath.Join(t.TempDir(), "oracle.db")
	runSQLite(t, oraPath, "SELECT 1;\n")

	queries := 0
	var connPragmas []string
	for i, c := range cases {
		if c.minVersion != [3]int{} {
			v := oracleVersion(t)
			if v[0] < c.minVersion[0] || v[0] == c.minVersion[0] && v[1] < c.minVersion[1] {
				continue
			}
		}
		if c.known {
			t.Logf("case %d known to differ: %s", i, firstLine(c.sql))
			continue
		}
		// A statement both engines refuse is a match: the corpus covers refusals, such as
		// a hint naming a partial index the query does not imply.
		want, oracleRefused := runSQLiteCmdOrError(t, oraPath, c.sql+";\n", connPragmas...)
		want = strings.TrimSpace(want)
		if v, ok := connPragmaSetting(c.sql); ok {
			connPragmas = append(connPragmas[:0], v)
		}
		var got string
		var ourErr error
		if isQueryStatement(c.sql) {
			rows, err := db.Query(c.sql)
			if err != nil {
				ourErr = err
			} else {
				got = strings.TrimSpace(rowsTextSQLite(collect(t, rows)))
				queries++
			}
		} else {
			if _, err := db.Exec(c.sql); err != nil {
				ourErr = err
			}
		}
		if oracleRefused {
			if ourErr == nil {
				t.Errorf("case %d: %s: the C library refused it, this engine returned %q",
					i, firstLine(c.sql), got)
			}
			continue
		}
		if ourErr != nil {
			t.Errorf("case %d: %s: %v", i, firstLine(c.sql), ourErr)
			continue
		}
		if got != want {
			t.Errorf("case %d:\n%s\ngot:\n%s\nwant:\n%s", i, c.sql, got, want)
		}
	}
	if queries < 60 {
		t.Fatalf("corpus ran only %d queries", queries)
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// isQueryStatement reports whether a statement produces rows.
func isQueryStatement(sql string) bool {
	i := skipSpace(sql, 0)
	if hasWordAt(sql, i, "SELECT") || hasWordAt(sql, i, "VALUES") ||
		hasWordAt(sql, i, "PRAGMA") || hasWordAt(sql, i, "EXPLAIN") {
		return true
	}
	if hasWordAt(sql, i, "WITH") {
		if _, _, body, err := parseWith(sql); err == nil {
			b := skipSpace(body, 0)
			if hasWordAt(body, b, "INSERT") || hasWordAt(body, b, "UPDATE") || hasWordAt(body, b, "DELETE") {
				_, _, ret := splitReturning(sql)
				return ret
			}
		}
		return true
	}
	// DML with RETURNING produces rows too.
	_, _, ok := splitReturning(sql)
	return ok
}

// rowsTextSQLite renders values the way the SQLite shell does, which is what
// the corpus compares against.
func rowsTextSQLite(rows [][]Value) string {
	var b strings.Builder
	for _, r := range rows {
		for i, v := range r {
			if i > 0 {
				b.WriteByte('|')
			}
			switch v.Kind {
			case KindNull:
			case KindInt:
				fmt.Fprintf(&b, "%d", v.Int)
			case KindFloat:
				b.WriteString(formatRealText(v.Float))
			default:
				b.Write(v.Bytes)
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// connPragmaSetting reports a connection setting the C shell must be told
// again for every statement, because each statement runs in a new process.
func connPragmaSetting(sql string) (string, bool) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "PRAGMA") {
		return "", false
	}
	i = skipSpace(sql, i+len("PRAGMA"))
	name, next, err := scanName(sql, i)
	if err != nil {
		return "", false
	}
	if !strings.EqualFold(name, "foreign_keys") {
		return "", false
	}
	j := skipSpace(sql, next)
	if j >= len(sql) || sql[j] != '=' {
		return "", false
	}
	val := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(sql[j+1:]), ";"))
	val = strings.ToUpper(val)
	if val == "ON" || val == "1" || val == "TRUE" {
		return "PRAGMA foreign_keys=ON", true
	}
	return "PRAGMA foreign_keys=OFF", true
}
