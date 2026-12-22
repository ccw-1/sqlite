package sqlite

import (
	"reflect"
	"testing"
)

func TestFTS5DeleteMarkerRoundTrip(t *testing.T) {
	terms := []fts5OutTerm{{
		term:   "alpha",
		marker: '0',
		docs: []fts5OutDoc{
			{rowid: 1, deleted: true},
			{rowid: 2, col: []int{0}, off: []int{0}},
			{rowid: 3, deleted: true},
		},
	}}
	pages, _, err := fts5PackSegmentInfo(terms, fts5PageSize)
	if err != nil {
		t.Fatal(err)
	}
	back, err := decodeFTS5Segment(pages)
	if err != nil {
		t.Fatal(err)
	}
	if len(back) != 1 {
		t.Fatalf("decoded %d terms", len(back))
	}
	got := back[0]
	if !reflect.DeepEqual(got.rowids, []int64{1, 2, 3}) {
		t.Fatalf("rowids = %v", got.rowids)
	}
	if !reflect.DeepEqual(got.deleted, []int64{1, 3}) {
		t.Fatalf("deleted = %v", got.deleted)
	}
	if len(got.docs) != 3 {
		t.Fatalf("docs = %d", len(got.docs))
	}
	for i, want := range []bool{true, false, true} {
		if got.docs[i].deleted != want {
			t.Fatalf("doc %d deleted = %v, want %v", i, got.docs[i].deleted, want)
		}
	}
}

func TestFTSMergeKeepsDeleteMarkers(t *testing.T) {
	older := []fts5Term{{
		marker: '0',
		term:   "alpha",
		rowids: []int64{1},
		docs:   []fts5Doc{{rowid: 1, deleted: true}},
	}}
	newer := []fts5Term{{
		marker: '0',
		term:   "alpha",
		rowids: []int64{1, 2},
		docs: []fts5Doc{
			{rowid: 1},
			{rowid: 2, col: []int{0}, off: []int{0}},
		},
	}}
	merged, ok := mergeFTS5Terms(older, newer)
	if !ok {
		t.Fatal("merge refused delete markers")
	}
	if len(merged) != 1 {
		t.Fatalf("merged %d terms", len(merged))
	}
	docs := merged[0].docs
	if len(docs) != 2 {
		t.Fatalf("merged docs = %d", len(docs))
	}
	wantRowids := []int64{1, 2}
	wantDeleted := []bool{false, false}
	for i := range docs {
		if docs[i].rowid != wantRowids[i] || docs[i].deleted != wantDeleted[i] {
			t.Fatalf("doc %d = rowid %d deleted %v, want rowid %d deleted %v",
				i, docs[i].rowid, docs[i].deleted, wantRowids[i], wantDeleted[i])
		}
	}
	pages, _, err := fts5PackSegmentInfo(merged, fts5PageSize)
	if err != nil {
		t.Fatal(err)
	}
	back, err := decodeFTS5Segment(pages)
	if err != nil {
		t.Fatal(err)
	}
	if len(back) != 1 || len(back[0].docs) != 2 {
		t.Fatalf("decoded %+v", back)
	}
	for i := range docs {
		if back[0].docs[i].rowid != docs[i].rowid || back[0].docs[i].deleted != docs[i].deleted {
			t.Fatalf("doc %d = %+v, want %+v", i, back[0].docs[i], docs[i])
		}
	}
	// The reverse order models a newer delete marker over an older posting.
	reversed, ok := mergeFTS5Terms(newer, older)
	if !ok {
		t.Fatal("reverse merge refused delete markers")
	}
	if len(reversed) != 1 || len(reversed[0].docs) != 2 {
		t.Fatalf("reverse merged %+v", reversed)
	}
	wantDeleted = []bool{true, false}
	for i := range reversed[0].docs {
		if reversed[0].docs[i].rowid != wantRowids[i] || reversed[0].docs[i].deleted != wantDeleted[i] {
			t.Fatalf("reverse doc %d = %+v, want rowid %d deleted %v",
				i, reversed[0].docs[i], wantRowids[i], wantDeleted[i])
		}
	}
}

func TestFTSDeleteMarkerCRead(t *testing.T) {
	path := t.TempDir() + "/marker.db"
	terms := []fts5OutTerm{{
		term:   "alpha",
		marker: '0',
		docs: []fts5OutDoc{
			{rowid: 1, deleted: true},
			{rowid: 2, col: []int{0}, off: []int{0}},
			{rowid: 3, deleted: true},
		},
	}}
	docs := [][]string{{"alpha"}, {"alpha"}, {"alpha"}}
	writeCFormatTerms(t, path, terms, docs, []int64{3}, fts5PageSize)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM ft_content WHERE id <> 2; DELETE FROM ft_docsize WHERE id <> 2"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "SELECT group_concat(rowid) FROM ft WHERE ft MATCH 'alpha';\n"+
		"PRAGMA integrity_check;\n")
	if out != "2\nok\n" {
		t.Fatalf("C answered %q", out)
	}
}

func TestFTSMergeDeleteMarkerCRead(t *testing.T) {
	path := t.TempDir() + "/merge_marker.db"
	terms := []fts5OutTerm{{
		term:   "alpha",
		marker: '0',
		docs: []fts5OutDoc{
			{rowid: 1, deleted: true},
			{rowid: 2, col: []int{0}, off: []int{0}},
			{rowid: 3, deleted: true},
		},
	}}
	docs := [][]string{{"alpha"}, {"alpha"}, {"alpha"}}
	writeCFormatTerms(t, path, terms, docs, []int64{3}, fts5PageSize)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM ft_content WHERE id <> 2; DELETE FROM ft_docsize WHERE id <> 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO ft(rowid, body) VALUES(1, 'alpha')"); err != nil {
		t.Fatal(err)
	}
	tab, err := db.Table("ft")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ok, err := tx.ftsMergeSegments(tab)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("merge refused segments with a delete marker")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "SELECT group_concat(rowid) FROM ft WHERE ft MATCH 'alpha';\n"+
		"PRAGMA integrity_check;\n")
	if out != "1,2\nok\n" {
		t.Fatalf("C answered %q", out)
	}
}
