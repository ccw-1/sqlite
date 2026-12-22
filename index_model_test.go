package sqlite

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
)

// An index b-tree has its own interior keys and its own seeks, so the model
// checks are repeated for a WITHOUT ROWID table and for a secondary index,
// forward, backward and at the edges.
func TestIndexModelAcrossLeaves(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "i.db"), Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, st := range []string{
		"CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID",
		"CREATE TABLE t(a INTEGER PRIMARY KEY, n INT)",
		"CREATE INDEX t_n ON t(n)",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	const rows = 800
	want := map[string]int{}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	sw, err := tx.Prepare("INSERT INTO w VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare("INSERT INTO t VALUES(?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < rows; i++ {
		k := fmt.Sprintf("key%04d", i)
		if _, err := sw.Exec(k, i); err != nil {
			t.Fatal(err)
		}
		want[k] = i
		if _, err := st.Exec(i+1, i%40); err != nil {
			t.Fatal(err)
		}
	}
	sw.Close()
	st.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, i := range []int{0, 1, 5, rows / 3, rows / 2, rows - 2, rows - 1} {
		k := keys[i]
		if got, exp := queryText(t, db, "SELECT v FROM w WHERE k = '"+k+"'"), strconv.Itoa(want[k]); got != exp && got != exp+"\n" {
			t.Fatalf("without rowid lookup %s: %q, want %q", k, got, exp)
		}
	}
	// A key range in key order, forward and backward.
	lo, hi := keys[100], keys[140]
	var forward []string
	for i := 100; i <= 140; i++ {
		forward = append(forward, fmt.Sprintf("%s|%d", keys[i], want[keys[i]]))
	}
	if got, exp := queryText(t, db, "SELECT k, v FROM w WHERE k BETWEEN '"+lo+"' AND '"+hi+"'"), joinLines(forward); strings_TrimSpace(got) != strings_TrimSpace(exp) {
		t.Fatalf("without rowid range: %q, want %q", got, exp)
	}
	if got, exp := queryText(t, db, "SELECT k FROM w WHERE k BETWEEN '"+lo+"' AND '"+hi+"' ORDER BY k DESC"), joinLines(justKeys(forward, 0)); strings_TrimSpace(got) != strings_TrimSpace(reverseAll(exp)) {
		t.Fatalf("without rowid reverse range: %q, want %q", got, exp)
	}
	// The secondary index, forward, backward, bounded and at the edges.
	for _, n := range []int{0, 7, 39} {
		var ids []string
		for i := 0; i < rows; i++ {
			if i%40 == n {
				ids = append(ids, strconv.Itoa(i+1))
			}
		}
		got := queryText(t, db, "SELECT a FROM t WHERE n = "+strconv.Itoa(n))
		if strings_TrimSpace(got) != strings_TrimSpace(joinLines(ids)) {
			t.Fatalf("index n=%d: %q, want %q", n, got, joinLines(ids))
		}
	}
	// min and max read the index edges.
	if got := queryText(t, db, "SELECT min(n), max(n) FROM t"); strings_TrimSpace(got) != "0|39" {
		t.Fatalf("min/max: %q", got)
	}
	// The last rows of the index in descending order.
	got := queryText(t, db, "SELECT n FROM t ORDER BY n DESC LIMIT 3")
	var exp []string
	count := 0
	for i := 39; i >= 0 && count < 3; i-- {
		for j := 0; j < rows && count < 3; j++ {
			if j%40 == i {
				exp = append(exp, strconv.Itoa(i))
				count++
			}
		}
	}
	if strings_TrimSpace(got) != strings_TrimSpace(joinLines(exp)) {
		t.Fatalf("descending index: %q, want %q", got, joinLines(exp))
	}
	// Updates and deletes through both trees, verified against the model.
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	upd, err := tx.Prepare("UPDATE w SET v = v + 1000 WHERE k = ?")
	if err != nil {
		t.Fatal(err)
	}
	del, err := tx.Prepare("DELETE FROM t WHERE a = ?")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < rows; i += 37 {
		k := keys[i]
		if _, err := upd.Exec(k); err != nil {
			t.Fatal(err)
		}
		want[k] += 1000
	}
	for i := 1; i <= rows; i += 53 {
		if _, err := del.Exec(i); err != nil {
			t.Fatal(err)
		}
	}
	upd.Close()
	del.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, 37, rows / 2, rows - 1} {
		k := keys[i]
		if got, exp := queryText(t, db, "SELECT v FROM w WHERE k = '"+k+"'"), strconv.Itoa(want[k]); got != exp && got != exp+"\n" {
			t.Fatalf("after update %s: %q, want %q", k, got, exp)
		}
	}
	if got := queryText(t, db, "SELECT count(*) FROM t"); strings_TrimSpace(got) != strconv.Itoa(countRemaining(rows, 53)) {
		t.Fatalf("after deletes: %q", got)
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok" && got != "ok\n" {
		t.Fatalf("integrity: %q", got)
	}
}

// justKeys turns "k|v" lines into "k" lines.
func justKeys(lines []string, _ int) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		for j := 0; j < len(l); j++ {
			if l[j] == '|' {
				out[i] = l[:j]
				break
			}
		}
	}
	return out
}

func reverseAll(s string) string {
	var lines []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '\n' {
			if i > start {
				lines = append(lines, s[start:i])
			}
			start = i + 1
		}
	}
	out := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if out != "" {
			out += "\n"
		}
		out += lines[i]
	}
	return out
}

// countRemaining counts the rowids of 1..rows that a delete every 53 rows left.
func countRemaining(rows, step int) int {
	n := 0
	for i := 1; i <= rows; i++ {
		if (i-1)%step != 0 {
			n++
		}
	}
	return n
}
