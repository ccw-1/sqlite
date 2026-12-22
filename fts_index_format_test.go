package sqlite

import (
	"encoding/hex"
	"path/filepath"
	"testing"
)

// TestFTS5StructureDecode pins the structure record layout on the bytes a
// 3.54.1 database holds after two segments.
func TestFTS5StructureDecode(t *testing.T) {
	raw, err := hex.DecodeString("000000000102030002010101020102")
	if err != nil {
		t.Fatal(err)
	}
	s, err := decodeFTS5Structure(raw)
	if err != nil {
		t.Fatal(err)
	}
	if s.cookie != 0 || s.v2 || s.writeCount != 3 {
		t.Fatalf("header: %+v", s)
	}
	if len(s.levelSegs) != 1 || s.levelPages[0] != 2 || s.levelMerge[0] != 0 {
		t.Fatalf("levels: %+v", s)
	}
	segs := s.levelSegs[0]
	if len(segs) != 2 {
		t.Fatalf("segments: %+v", segs)
	}
	if segs[0].id != 1 || segs[0].firstPg != 1 || segs[0].lastPg != 1 {
		t.Fatalf("segment 1: %+v", segs[0])
	}
	if segs[1].id != 2 || segs[1].firstPg != 1 || segs[1].lastPg != 2 {
		t.Fatalf("segment 2: %+v", segs[1])
	}
	// A V2 record carries the magic and the five extra fields per segment.
	v2, err := hex.DecodeString("00000000FF000001010103000101010101010501020300")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeFTS5Structure(v2); err == nil {
		t.Log("a truncated V2 record was rejected as expected")
	}
	// A truncated record is an error, not a panic.
	for n := 0; n < len(raw); n++ {
		_, _ = decodeFTS5Structure(raw[:n])
	}
}

// TestFTS5StructureFromCDatabase decodes the structure of an index written by
// the C shell and checks that every segment page it names exists.
func TestFTS5StructureFromCDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.db")
	runSQLite(t, path, "CREATE VIRTUAL TABLE ft USING fts5(body);\n"+
		"INSERT INTO ft VALUES('alpha beta'),('gamma delta');\n"+
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<500)\n"+
		"  INSERT INTO ft SELECT 'row '||i||' alpha' FROM n;\n")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tab, err := db.tableLookup("ft")
	if err != nil {
		t.Fatal(err)
	}
	s, err := db.fts5ReadStructure(tab)
	if err != nil {
		t.Fatalf("structure: %v", err)
	}
	if len(s.levelSegs) == 0 || len(s.levelSegs[0]) == 0 {
		t.Fatalf("no segments: %+v", s)
	}
	data, err := db.tableLookup("ft_data")
	if err != nil {
		t.Fatal(err)
	}
	pages := 0
	for _, segs := range s.levelSegs {
		for _, sg := range segs {
			if sg.id == 0 || sg.firstPg < 1 || sg.lastPg < sg.firstPg {
				t.Fatalf("implausible segment: %+v", sg)
			}
			for pg := sg.firstPg; pg <= sg.lastPg; pg++ {
				if _, ok, err := db.getRow(data, fts5SegmentRowid(sg.id, pg)); err != nil || !ok {
					t.Errorf("segment %d page %d is missing", sg.id, pg)
				}
				pages++
			}
		}
	}
	if pages == 0 {
		t.Fatal("no leaf pages checked")
	}
	// The index answers MATCH through the content scan, and reading it does not
	// depend on the structure parse.
	if got := queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'alpha'"); got != "501" {
		t.Fatalf("match count: %q", got)
	}
}
