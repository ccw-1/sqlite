package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

// A leaf page the C library wrote re-encodes to the same bytes.
func TestFTSEncodeLeafMatchesC(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name  string
		setup string
	}{
		{"one column", "CREATE VIRTUAL TABLE ft USING fts5(body);\n" +
			"INSERT INTO ft VALUES('a b c');\nINSERT INTO ft VALUES('a');\n"},
		{"two columns", "CREATE VIRTUAL TABLE ft USING fts5(a,b);\n" +
			"INSERT INTO ft VALUES('p q','p');\nINSERT INTO ft VALUES('p','q');\n"},
		{"three columns", "CREATE VIRTUAL TABLE ft USING fts5(a,b,c);\n" +
			"INSERT INTO ft VALUES('x y z','y','z x');\nINSERT INTO ft VALUES('z','x y z','q');\n"},
		{"shared prefix", "CREATE VIRTUAL TABLE ft USING fts5(body);\n" +
			"INSERT INTO ft VALUES('alpha alphabet alpine');\nINSERT INTO ft VALUES('alphabet alpine');\n"},
	}
	for _, c := range cases {
		path := filepath.Join(dir, c.name+".db")
		runSQLite(t, path, c.setup)
		db, err := Open(path)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		data, err := db.tableLookup("ft_data")
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		pages := 0
		err = db.scanTable(data, func(rowid int64, vals []Value) error {
			// Only segment pages carry the encoding; the other %_data rows are
			// the structure record and the averages.
			if len(vals) < 2 || vals[1].Kind != KindBlob || rowid < 1<<36 {
				return nil
			}
			blob := vals[1].Bytes
			terms, err := decodeFTS5Leaf(blob)
			if err != nil || len(terms) == 0 {
				return err
			}
			var out []fts5OutTerm
			for _, tm := range terms {
				ot := fts5OutTerm{term: tm.term, marker: tm.marker}
				for _, d := range tm.docs {
					ot.docs = append(ot.docs, fts5OutDoc{rowid: d.rowid, col: d.col, off: d.off})
				}
				out = append(out, ot)
			}
			enc, err := fts5EncodeLeaf(out)
			if err != nil {
				return err
			}
			pages++
			if string(enc) != string(blob) {
				t.Fatalf("%s page %d:\n got %x\nwant %x", c.name, rowid, enc, blob)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		db.Close()
		if pages == 0 {
			t.Fatalf("%s: no leaf pages to compare", c.name)
		}
	}
}

// A segment packs into pages that the C library reads back: a term and its whole
// doclist stay on one page, the packer closes a page before a term that would not
// fit, and it never writes a page that starts mid-doclist (the layout it used to
// write for those, which the C library rejects). A doclist longer than the target
// size gets a page of its own, which is longer than the target size.
func TestFTSEncodePackSegment(t *testing.T) {
	// Many short doclists share pages.
	var many []fts5OutTerm
	for wi := 0; wi < 200; wi++ {
		ot := fts5OutTerm{term: "w" + strconv.Itoa(wi), marker: '0'}
		for i := int64(1); i <= 10; i++ {
			ot.docs = append(ot.docs, fts5OutDoc{
				rowid: i, col: []int{0}, off: []int{int(i * 3)},
			})
		}
		many = append(many, ot)
	}
	pages, err := fts5PackSegment(many, 512)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) < 3 {
		t.Fatalf("%d pages, expected a multi page segment", len(pages))
	}
	for i, pg := range pages {
		if off := int(pg[0])<<8 | int(pg[1]); off != 0 {
			t.Fatalf("page %d starts mid-doclist (rowid offset %d)", i+1, off)
		}
		if len(pg) > 512 {
			t.Fatalf("page %d is %d bytes with only short doclists", i+1, len(pg))
		}
	}
	if got, err := decodeFTS5Segment(pages); err != nil {
		t.Fatal(err)
	} else if len(got) != len(many) {
		t.Fatalf("%d terms decoded, want %d", len(got), len(many))
	}
	// One term with a doclist longer than the target size gets its own page.
	long := []fts5OutTerm{{term: "alpha", marker: '0'}}
	for i := int64(1); i <= 400; i++ {
		long[0].docs = append(long[0].docs, fts5OutDoc{
			rowid: i, col: []int{0, 1}, off: []int{int(i), int(i * 2)},
		})
	}
	pages, err = fts5PackSegment(long, 512)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 1 || len(pages[0]) <= 512 {
		t.Fatalf("%d pages, first %d bytes: a long doclist wants one page of its own", len(pages), len(pages[0]))
	}
	got, err := decodeFTS5Segment(pages)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0].rowids) != 400 {
		t.Fatalf("decoded %d terms, %d rowids", len(got), len(got[0].rowids))
	}
	for j, d := range long[0].docs {
		if got[0].rowids[j] != d.rowid {
			t.Fatalf("rowid %d = %d, want %d", j, got[0].rowids[j], d.rowid)
		}
		g := got[0].docs[j]
		if len(g.col) != len(d.col) || len(g.off) != len(d.off) {
			t.Fatalf("doc %d has %d/%d positions, want %d/%d", j, len(g.col), len(g.off), len(d.col), len(d.off))
		}
		for k := range d.col {
			if g.col[k] != d.col[k] || g.off[k] != d.off[k] {
				t.Fatalf("doc %d position %d = %d/%d, want %d/%d", j, k, g.col[k], g.off[k], d.col[k], d.off[k])
			}
		}
	}
}

// Position lists encode and decode across a column change and a gap.
func TestFTSEncodePositions(t *testing.T) {
	cases := [][]fts5OutDoc{
		{{rowid: 1, col: []int{0}, off: []int{0}}},
		{{rowid: 1, col: []int{0, 0, 0}, off: []int{0, 1, 2}}},
		{{rowid: 1, col: []int{0, 0, 1, 1, 2}, off: []int{3, 9, 0, 7, 100}}},
		{{rowid: 5, col: []int{1}, off: []int{42}}},
	}
	for _, docs := range cases {
		blob := fts5EncodeDoclist(nil, docs)
		var deleted []int64
		rowids, got, truncated, err := decodeFTS5Doclist(blob, 0, len(blob), len(blob), true, &fts5DoclistState{}, &deleted)
		if err != nil {
			t.Fatalf("%v", err)
		}
		if truncated || len(rowids) != len(docs) {
			t.Fatalf("%d rowids, want %d", len(rowids), len(docs))
		}
		for i, d := range docs {
			if rowids[i] != d.rowid {
				t.Fatalf("rowid %d = %d, want %d", i, rowids[i], d.rowid)
			}
			g := got[i]
			if len(g.col) != len(d.col) || len(g.off) != len(d.off) {
				t.Fatalf("doc %d has %d/%d positions, want %d/%d", i, len(g.col), len(g.off), len(d.col), len(d.off))
			}
			for k := range d.col {
				if g.col[k] != d.col[k] || g.off[k] != d.off[k] {
					t.Fatalf("doc %d position %d = %d/%d, want %d/%d", i, k, g.col[k], g.off[k], d.col[k], d.off[k])
				}
			}
		}
	}
}
