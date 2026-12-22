package sqlite

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
)

// A table that spans many leaves must behave exactly like a model of its rows:
// lookups by rowid, ranges with open and closed ends, full scans, updates and
// deletes. The rowid seek compares the keys of the interior pages, so a table of
// one leaf would not exercise the code that matters.
func TestTableModelAcrossLeaves(t *testing.T) {
	for _, pageSize := range []int{512, 4096} {
		for _, withIndex := range []bool{false, true} {
			name := fmt.Sprintf("page%d/index%v", pageSize, withIndex)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				db, err := Create(filepath.Join(dir, "m.db"), Options{PageSize: pageSize})
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, n INT)"); err != nil {
					t.Fatal(err)
				}
				if withIndex {
					if _, err := db.Exec("CREATE INDEX t_n ON t(n)"); err != nil {
						t.Fatal(err)
					}
				}
				rows := map[int64]string{}
				state := uint64(7)
				next := func(n int) int {
					state = state*6364136223846793005 + 1442695040888963407
					return int((state >> 33) % uint64(n))
				}
				commit := func(stmts []string) {
					t.Helper()
					if len(stmts) == 0 {
						return
					}
					tx, err := db.Begin()
					if err != nil {
						t.Fatal(err)
					}
					for _, st := range stmts {
						if _, err := tx.Exec(st); err != nil {
							tx.Rollback()
							t.Fatalf("%s: %v", st, err)
						}
					}
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				}
				// Fill the table so that it has many leaves.
				var stmts []string
				for i := 1; i <= 1200; i++ {
					v := "v" + strconv.Itoa(i)
					stmts = append(stmts, "INSERT INTO t(a, b, n) VALUES("+strconv.Itoa(i)+", '"+v+"', "+strconv.Itoa(i%50)+")")
					rows[int64(i)] = v
					if len(stmts) == 200 {
						commit(stmts)
						stmts = nil
					}
				}
				commit(stmts)
				check := func() {
					t.Helper()
					// Every row is found by its rowid and its value is right.
					for id, want := range rows {
						got := queryText(t, db, "SELECT b FROM t WHERE a = "+strconv.FormatInt(id, 10))
						if got != want && got != want+"\n" {
							t.Fatalf("rowid %d: %q, want %q", id, got, want)
						}
					}
					// The scan count and the aggregate agree with the model.
					if got, want := queryText(t, db, "SELECT count(*) FROM t"), strconv.Itoa(len(rows)); got != want && got != want+"\n" {
						t.Fatalf("count %q, want %q", got, want)
					}
					// A range returns the rows of the model in rowid order.
					lo, hi := int64(100), int64(160)
					var want []string
					for id := lo; id <= hi; id++ {
						if v, ok := rows[id]; ok {
							want = append(want, strconv.FormatInt(id, 10)+"|"+v)
						}
					}
					got := queryText(t, db, "SELECT a, b FROM t WHERE a BETWEEN 100 AND 160")
					if strings_TrimSpace(got) != strings_TrimSpace(joinLines(want)) {
						t.Fatalf("range: %q, want %q", got, joinLines(want))
					}
					// The same range backwards.
					desc := queryText(t, db, "SELECT a, b FROM t WHERE a BETWEEN 100 AND 160 ORDER BY a DESC")
					if strings_TrimSpace(desc) != strings_TrimSpace(joinLines(reverseLines(want))) {
						t.Fatalf("reverse range: %q, want %q", desc, joinLines(reverseLines(want)))
					}
					if withIndex {
						// An equality on the indexed column finds every row.
						n := next(50)
						var ids []int64
						for id, v := range rows {
							_ = v
							if int(id)%50 == n {
								ids = append(ids, id)
							}
						}
						sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
						var wantIdx []string
						for _, id := range ids {
							wantIdx = append(wantIdx, fmt.Sprintf("%d|%s", id, rows[id]))
						}
						gotIdx := queryText(t, db, "SELECT a, b FROM t WHERE n = "+strconv.Itoa(n))
						if strings_TrimSpace(gotIdx) != strings_TrimSpace(joinLines(wantIdx)) {
							t.Fatalf("index lookup: %q, want %q", gotIdx, joinLines(wantIdx))
						}
					}
				}
				check()
				// Random updates and deletes, then check again.
				for round := 0; round < 5; round++ {
					var stmts []string
					for i := 0; i < 20; i++ {
						id := int64(1 + next(1200))
						switch next(3) {
						case 0:
							v := "u" + strconv.Itoa(round) + "_" + strconv.FormatInt(id, 10)
							stmts = append(stmts, "UPDATE t SET b = '"+v+"' WHERE a = "+strconv.FormatInt(id, 10))
							if _, ok := rows[id]; ok {
								rows[id] = v
							}
						case 1:
							stmts = append(stmts, "DELETE FROM t WHERE a = "+strconv.FormatInt(id, 10))
							delete(rows, id)
						default:
							stmts = append(stmts, "INSERT OR IGNORE INTO t(a, b, n) VALUES("+strconv.FormatInt(id, 10)+", 'r"+strconv.Itoa(round)+"', "+strconv.Itoa(int(id)%50)+")")
							if _, ok := rows[id]; !ok {
								rows[id] = "r" + strconv.Itoa(round)
							}
						}
					}
					commit(stmts)
					check()
				}
				if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
					t.Fatalf("integrity: %q", got)
				}
			})
		}
	}
}

func joinLines(lines []string) string {
	out := ""
	for i, l := range lines {
		if i > 0 {
			out += "\n"
		}
		out += l
	}
	return out
}

func reverseLines(lines []string) []string {
	out := make([]string, len(lines))
	for i := range lines {
		out[i] = lines[len(lines)-1-i]
	}
	return out
}

func strings_TrimSpace(s string) string {
	for len(s) > 0 && (s[0] == '\n' || s[0] == ' ') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == ' ') {
		s = s[:len(s)-1]
	}
	return s
}
