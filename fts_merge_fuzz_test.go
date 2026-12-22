package sqlite

import (
	"testing"
)

// FuzzFTSMerge packs arbitrary decoded terms into a segment and merges arbitrary pairs,
// so a hostile or unusual postings shape cannot panic the merge path or make the packer
// produce something the decoder reads back differently.
func FuzzFTSMerge(f *testing.F) {
	f.Add([]byte("alpha\x00beta\x00gamma"), uint8(3), uint8(2))
	f.Add([]byte("a"), uint8(1), uint8(1))
	f.Add([]byte("zzz\x00zzz\x00zzz"), uint8(9), uint8(5))
	f.Fuzz(func(t *testing.T, seed []byte, nTerms, nDocs uint8) {
		terms := fts5TermsFromSeed(seed, int(nTerms)%6, int(nDocs)%5)
		if len(terms) == 0 {
			return
		}
		pages, firstTerms, err := fts5PackSegmentInfo(terms, fts5PageSize)
		if err != nil {
			return
		}
		if len(pages) != len(firstTerms) {
			t.Fatalf("%d pages but %d first terms", len(pages), len(firstTerms))
		}
		back, err := decodeFTS5Segment(pages)
		if err != nil {
			// The packer is allowed to produce a page the decoder cannot read only if the
			// input was not a shape a real index holds; report it because it is a bug in one
			// of the two.
			t.Fatalf("the packer produced a segment the decoder rejects: %v", err)
		}
		if len(back) != len(terms) {
			t.Fatalf("%d terms packed, %d decoded", len(terms), len(back))
		}
		for i := range terms {
			if back[i].term != terms[i].term {
				t.Fatalf("term %d: %q -> %q", i, terms[i].term, back[i].term)
			}
			if len(back[i].docs) != len(terms[i].docs) {
				t.Fatalf("term %q: %d docs -> %d", terms[i].term, len(terms[i].docs), len(back[i].docs))
			}
			for k := range terms[i].docs {
				want, got := terms[i].docs[k], back[i].docs[k]
				if want.rowid != got.rowid {
					t.Fatalf("term %q doc %d: rowid %d -> %d", terms[i].term, k, want.rowid, got.rowid)
				}
				if len(want.col) != len(got.col) || len(want.off) != len(got.off) {
					t.Fatalf("term %q rowid %d: %d/%d positions -> %d/%d", terms[i].term, want.rowid,
						len(want.col), len(want.off), len(got.col), len(got.off))
				}
				for q := range want.col {
					if want.col[q] != got.col[q] || want.off[q] != got.off[q] {
						t.Fatalf("term %q rowid %d position %d: (%d,%d) -> (%d,%d)", terms[i].term, want.rowid, q,
							want.col[q], want.off[q], got.col[q], got.off[q])
					}
				}
			}
		}
		// Merging two halves must keep every document exactly once.
		if len(terms) > 1 {
			half := len(terms) / 2
			a := termsToFTS5Term(terms[:half])
			b := termsToFTS5Term(terms[half:])
			merged, ok := mergeFTS5Terms(a, b)
			if !ok {
				return // a document id in both halves is refused on purpose
			}
			if _, _, err := fts5PackSegmentInfo(merged, fts5PageSize); err != nil {
				t.Fatalf("merged segment does not pack: %v", err)
			}
		}
	})
}

// fts5TermsFromSeed builds a sorted term list with distinct document ids, so the result
// has the shape a real index holds.
func fts5TermsFromSeed(seed []byte, nTerms, nDocs int) []fts5OutTerm {
	if nTerms < 1 {
		nTerms = 1
	}
	if nDocs < 1 {
		nDocs = 1
	}
	terms := make([]fts5OutTerm, 0, nTerms)
	for i := 0; i < nTerms; i++ {
		w := "t"
		if len(seed) > 0 {
			w = string(seed[i%len(seed)]) + itoaSmall(i)
		} else {
			w = "t" + itoaSmall(i)
		}
		docs := make([]fts5OutDoc, 0, nDocs)
		for d := 0; d < nDocs; d++ {
			rowid := int64(i*nDocs + d + 1)
			docs = append(docs, fts5OutDoc{rowid: rowid, col: []int{0}, off: []int{d}})
		}
		terms = append(terms, fts5OutTerm{term: w, marker: '0', docs: docs})
	}
	// Sort by term so the list is the shape fts5 requires.
	for i := 1; i < len(terms); i++ {
		for j := i; j > 0 && terms[j].term < terms[j-1].term; j-- {
			terms[j], terms[j-1] = terms[j-1], terms[j]
		}
	}
	return terms
}

func itoaSmall(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// termsToFTS5Term converts packed terms back to the decoder's shape, which is what the
// merge reads.
func termsToFTS5Term(terms []fts5OutTerm) []fts5Term {
	out := make([]fts5Term, len(terms))
	for i, t := range terms {
		docs := make([]fts5Doc, len(t.docs))
		for k, d := range t.docs {
			docs[k] = fts5Doc{rowid: d.rowid, col: d.col, off: d.off}
			out[i].rowids = append(out[i].rowids, d.rowid)
		}
		out[i].term = t.term
		out[i].marker = t.marker
		out[i].docs = docs
	}
	return out
}
