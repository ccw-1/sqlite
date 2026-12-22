package sqlite

import (
	"testing"
)

// FuzzDecodeRecord checks the record decoder against arbitrary bytes: it must
// either return a value list or an error, never panic and never claim a
// gigantic allocation for a short input.
func FuzzDecodeRecord(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0})
	f.Add([]byte{1, 1})
	f.Add([]byte{2, 0, 1, 'a'})
	f.Add([]byte{3, 2, 1, 0x7f})
	f.Add([]byte{4, 0x81, 0x01, 0x30})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			t.Skip()
		}
		vals, err := DecodeRecord(data)
		if err != nil {
			return
		}
		if len(vals) > len(data)+1 {
			t.Fatalf("%d values from %d bytes", len(vals), len(data))
		}
	})
}

// FuzzParsePageHeader walks arbitrary bytes as a b-tree page header: a header
// or an error, never a panic.
func FuzzParsePageHeader(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0x0d})
	f.Add(make([]byte, 12))
	f.Add([]byte{0x05, 0, 0, 0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 4096 {
			t.Skip()
		}
		page := data
		if len(page) < 12 {
			padded := make([]byte, 12)
			copy(padded, page)
			page = padded
		}
		ph, err := parsePageHeader(page, 2)
		if err != nil {
			return
		}
		if ph.nCells < 0 || ph.contentStart < 0 {
			t.Fatalf("negative field: %+v", ph)
		}
		// Reading a cell offset must not panic either.
		for i := 0; i < ph.nCells && i < 4; i++ {
			_, _ = cellOffset(page, ph, i)
		}
	})
}

// FuzzParseSQL feeds arbitrary text to the statement parsers: each either
// parses or reports an error.
func FuzzParseSQL(f *testing.F) {
	seeds := []string{
		"SELECT 1",
		"SELECT a, count(*) FROM t WHERE a>? GROUP BY a ORDER BY 2 DESC LIMIT 1",
		"INSERT INTO t VALUES(1,'x')",
		"UPDATE t SET (a,b)=(1,2) FROM (SELECT 1) WHERE a=1",
		"WITH c AS (SELECT 1) SELECT * FROM c",
		"CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT DEFAULT 'x', CHECK(a>0))",
		"CREATE INDEX i ON t(a) WHERE b IS NOT NULL",
		"SELECT \"a\" FROM \"t\" WHERE 'x'--\n",
		"SELECT (1,2) IN ((1,2)) AND json_extract('{\"a\":1}','$.a')",
		"PRAGMA table_info('t')",
		"SELECT * FROM t WHERE t MATCH 'a b OR c*' ",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, sql string) {
		if len(sql) > 4096 {
			t.Skip()
		}
		_, _ = parseSelect(sql)
		_, _ = parseExprText(sql)
		_, _, _ = parseInsertPlan(sql)
		_, _ = parseUpdate(sql)
		_, _, _, _, _ = splitUpdateFromSubquery(sql)
		_, _, _ = splitInsertUpsert(sql)
		_, _, _ = splitReturning(sql)
		_, _, _ = splitTopLevelCompound(sql)
		_, _ = parseFTSQuery(sql)
		_ = validateSQL(sql)
	})
}

// FuzzParseHeader checks the 100 byte database header parser.
func FuzzParseHeader(f *testing.F) {
	h := make([]byte, headerSize)
	copy(h, "SQLite format 3\x00")
	h[16] = 0x10
	h[18], h[19] = 1, 1
	h[20], h[21] = 0, 0
	h[22] = 1
	h[23] = 1
	f.Add(h)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 4096 {
			t.Skip()
		}
		page := data
		if len(page) < headerSize {
			padded := make([]byte, headerSize)
			copy(padded, page)
			page = padded
		}
		hd, err := parseHeader(page[:headerSize])
		if err != nil {
			return
		}
		if hd.PageSize < 0 {
			t.Fatalf("negative page size %d", hd.PageSize)
		}
	})
}
