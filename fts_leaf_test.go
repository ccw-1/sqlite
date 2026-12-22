package sqlite

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// leafTerms decodes every leaf page of a full text table's first index level.
func leafTerms(t *testing.T, db *DB, tab *Table) []fts5Term {
	t.Helper()
	s, err := db.fts5ReadStructure(tab)
	if err != nil {
		t.Fatalf("structure: %v", err)
	}
	data, err := db.tableLookup(tab.Name + "_data")
	if err != nil {
		t.Fatal(err)
	}
	var out []fts5Term
	for _, segs := range s.levelSegs {
		for _, sg := range segs {
			var pages [][]byte
			for pg := sg.firstPg; pg <= sg.lastPg; pg++ {
				vals, ok, err := db.getRow(data, fts5SegmentRowid(sg.id, pg))
				if err != nil || !ok || len(vals) < 2 || vals[1].Kind != KindBlob {
					t.Fatalf("segment %d page %d: %v", sg.id, pg, err)
				}
				pages = append(pages, vals[1].Bytes)
			}
			terms, err := decodeFTS5Segment(pages)
			if err != nil {
				t.Fatalf("segment %d: %v", sg.id, err)
			}
			out = append(out, terms...)
		}
	}
	return out
}

// TestFTS5LeafMatchesVocab decodes the terms and doclists of an index the C
// shell wrote and compares them with the C library's own vocabulary table.
func TestFTS5LeafMatchesVocab(t *testing.T) {
	cases := []string{
		"CREATE VIRTUAL TABLE ft USING fts5(body);\nINSERT INTO ft VALUES('alpha beta'),('gamma alpha delta');\n",
		"CREATE VIRTUAL TABLE ft USING fts5(body);\nINSERT INTO ft VALUES('zebra yak');\n",
		"CREATE VIRTUAL TABLE ft USING fts5(body, tokenize='trigram');\nINSERT INTO ft VALUES('zebra yak');\n",
		"CREATE VIRTUAL TABLE ft USING fts5(a, b);\nINSERT INTO ft VALUES('one two','three one'),('two',NULL);\n",
	}
	for i, ddl := range cases {
		path := filepath.Join(t.TempDir(), fmt.Sprintf("c%d.db", i))
		runSQLite(t, path, ddl)
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		tab, err := db.tableLookup("ft")
		if err != nil {
			t.Fatal(err)
		}
		terms := leafTerms(t, db, tab)
		// Our view: term -> set of rowids, plus the marker byte.
		ours := map[string]map[int64]bool{}
		for _, term := range terms {
			if term.marker != '0' {
				t.Errorf("case %d: term %q has marker %q", i, term.term, term.marker)
			}
			set := ours[term.term]
			if set == nil {
				set = map[int64]bool{}
				ours[term.term] = set
			}
			for _, rid := range term.rowids {
				set[rid] = true
			}
		}
		db.Close()
		// The C library's instance vocabulary: one row per (term, document,
		// column, offset); the row mode counts documents instead of naming them.
		out := runSQLite(t, path, "CREATE VIRTUAL TABLE v USING fts5vocab(ft, 'instance');\nSELECT term, doc FROM v;\n")
		want := map[string]map[int64]bool{}
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			line = strings.TrimRight(line, "\r")
			if line == "" {
				continue
			}
			parts := strings.SplitN(line, "|", 2)
			if len(parts) != 2 {
				t.Fatalf("case %d: vocab line %q", i, line)
			}
			var doc int64
			if _, err := fmt.Sscan(parts[1], &doc); err != nil {
				t.Fatalf("case %d: doc %q", i, parts[1])
			}
			set := want[parts[0]]
			if set == nil {
				set = map[int64]bool{}
				want[parts[0]] = set
			}
			set[doc] = true
		}
		if len(ours) != len(want) {
			t.Fatalf("case %d: %d terms decoded, vocab has %d:\nours %v\nwant %v", i, len(ours), len(want), sortedKeys(ours), sortedKeys(want))
		}
		for term, wset := range want {
			oset, ok := ours[term]
			if !ok {
				t.Errorf("case %d: term %q missing", i, term)
				continue
			}
			if len(oset) != len(wset) {
				t.Errorf("case %d: term %q rowids %v, want %v", i, term, sortedSet(oset), sortedSet(wset))
				continue
			}
			for doc := range wset {
				if !oset[doc] {
					t.Errorf("case %d: term %q missing doc %d", i, term, doc)
				}
			}
		}
	}
}

// A doclist that outgrows one page is decoded as far as the page reaches and
// marked truncated, without an error.
func TestFTS5LeafMultiPageDoclist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE ft USING fts5(body);\n"+
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<400)\n"+
		"  INSERT INTO ft SELECT 'common token'||i FROM n;\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tab, err := db.tableLookup("ft")
	if err != nil {
		t.Fatal(err)
	}
	terms := leafTerms(t, db, tab)
	common := 0
	truncated := 0
	for _, term := range terms {
		if term.term == "common" {
			common += len(term.rowids)
		}
		if term.truncated {
			truncated++
		}
	}
	if common == 0 {
		t.Fatal("the repeated term decoded no rowids")
	}
	// The vocabulary still answers through the content scan.
	if got := queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'common'"); got != "400" {
		t.Fatalf("match count: %q", got)
	}
	t.Logf("decoded %d rowids of the repeated term, %d truncated doclists", common, truncated)
}

func sortedKeys(m map[string]map[int64]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedSet(m map[int64]bool) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// TestFTS5LeafPositions compares every decoded token position (term, document,
// column, offset) with the C library's instance vocabulary.
func TestFTS5LeafPositions(t *testing.T) {
	cases := []string{
		"CREATE VIRTUAL TABLE ft USING fts5(a, b);\nINSERT INTO ft VALUES('one two','three one'),('two',NULL),('one','one two three');\n",
		"CREATE VIRTUAL TABLE ft USING fts5(body);\nINSERT INTO ft VALUES('the quick brown fox'),('the lazy dog the end');\n",
		"CREATE VIRTUAL TABLE ft USING fts5(body, tokenize='trigram');\nINSERT INTO ft VALUES('abcabd'),('bcd abc');\n",
	}
	for i, ddl := range cases {
		path := filepath.Join(t.TempDir(), fmt.Sprintf("p%d.db", i))
		runSQLite(t, path, ddl)
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		tab, err := db.tableLookup("ft")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, term := range leafTerms(t, db, tab) {
			for _, d := range term.docs {
				for k := range d.col {
					col := ""
					if d.col[k] >= 0 && d.col[k] < len(tab.Columns) {
						col = tab.Columns[d.col[k]].Name
					}
					got = append(got, fmt.Sprintf("%s|%d|%s|%d", term.term, d.rowid, col, d.off[k]))
				}
			}
		}
		db.Close()
		out := runSQLite(t, path, "CREATE VIRTUAL TABLE v USING fts5vocab(ft, 'instance');\nSELECT term, doc, col, offset FROM v;\n")
		var want []string
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if line != "" {
				want = append(want, line)
			}
		}
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("case %d: positions differ\ngot:\n%s\nwant:\n%s", i, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// TestFTS5SegmentFollowsSplitDoclists follows a doclist across the page
// boundaries of a segment: every rowid must match the C library, and every
// position except those of an entry whose list was split must match too.
func TestFTS5SegmentFollowsSplitDoclists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "split.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE ft USING fts5(body);\n"+
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<3000)\n"+
		"  INSERT INTO ft SELECT 'common token '||i FROM n;\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tab, err := db.tableLookup("ft")
	if err != nil {
		t.Fatal(err)
	}
	terms := leafTerms(t, db, tab)
	db.Close()
	ourRows := map[string]map[int64]bool{}
	var positions []string
	skipped := 0
	for _, term := range terms {
		skipped += term.positionsSkipped
		if ourRows[term.term] == nil {
			ourRows[term.term] = map[int64]bool{}
		}
		for _, r := range term.rowids {
			ourRows[term.term][r] = true
		}
		for _, d := range term.docs {
			for k := range d.col {
				col := ""
				if d.col[k] >= 0 && d.col[k] < len(tab.Columns) {
					col = tab.Columns[d.col[k]].Name
				}
				positions = append(positions, fmt.Sprintf("%s|%d|%s|%d", term.term, d.rowid, col, d.off[k]))
			}
		}
	}
	out := runSQLite(t, path, "CREATE VIRTUAL TABLE v USING fts5vocab(ft, 'instance');\nSELECT term, doc, col, offset FROM v;\n")
	wantPos := map[string]bool{}
	wantRows := map[string]map[int64]bool{}
	total := 0
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		total++
		parts := strings.SplitN(line, "|", 4)
		var doc int64
		if _, err := fmt.Sscan(parts[1], &doc); err != nil {
			t.Fatalf("doc %q", parts[1])
		}
		if wantRows[parts[0]] == nil {
			wantRows[parts[0]] = map[int64]bool{}
		}
		wantRows[parts[0]][doc] = true
		wantPos[line] = true
	}
	// Every rowid of every term matches the C library, despite the splits.
	if len(ourRows) != len(wantRows) {
		t.Fatalf("%d terms decoded, C has %d", len(ourRows), len(wantRows))
	}
	for term, rows := range wantRows {
		if len(rows) != len(ourRows[term]) {
			t.Errorf("term %q: %d rowids, C has %d", term, len(ourRows[term]), len(rows))
			continue
		}
		for r := range rows {
			if !ourRows[term][r] {
				t.Errorf("term %q missing doc %d", term, r)
			}
		}
	}
	// Split position lists are recovered from their continuation pages.
	if skipped != 0 {
		t.Errorf("%d split entries were not recovered", skipped)
	}
	ourPos := make(map[string]bool, len(positions))
	for _, line := range positions {
		ourPos[line] = true
		if !wantPos[line] {
			t.Errorf("position not in the C vocabulary: %q", line)
		}
	}
	for line := range wantPos {
		if !ourPos[line] {
			t.Errorf("C position missing from the decoded segment: %q", line)
		}
	}
	if len(positions) != total {
		t.Errorf("decoded %d positions, C has %d", len(positions), total)
	}
	t.Logf("%d positions recovered, C %d", len(positions), total)
}
