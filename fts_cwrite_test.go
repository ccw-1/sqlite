package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
)

// writeCFormatIndex builds a database holding a full text table whose index
// this engine wrote in the C layout: the shadow tables are plain tables, and the
// sqlite_master row is inserted with writable_schema.
func writeCFormatIndex(t *testing.T, path string, docs [][]string, pageSize int) {
	t.Helper()
	tok := ftsDefaultTokenizer()
	terms, perColumn := fts5TermsFromDocs(docs, tok)
	writeCFormatTerms(t, path, terms, docs, perColumn, pageSize)
}

// writeCFormatTerms writes a C-layout full text table from prebuilt terms.
func writeCFormatTerms(t *testing.T, path string, terms []fts5OutTerm, docs [][]string, perColumn []int64, pageSize int) {
	t.Helper()
	writeCFormatTermsMode(t, path, terms, docs, perColumn, pageSize, false)
}

// writeCFormatTermsMode also writes a columnsize=0 table, which has no size
// rows and leaves document existence to the segments.
func writeCFormatTermsMode(t *testing.T, path string, terms []fts5OutTerm, docs [][]string, perColumn []int64, pageSize int, columnsize0 bool) {
	t.Helper()
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	docsizeSchema := "CREATE TABLE ft_docsize(id INTEGER PRIMARY KEY, sz BLOB)"
	virtualSQL := "CREATE VIRTUAL TABLE ft USING fts5(body)"
	if columnsize0 {
		docsizeSchema = "CREATE TABLE ft_docsize(id INTEGER PRIMARY KEY)"
		virtualSQL = "CREATE VIRTUAL TABLE ft USING fts5(body, columnsize=0)"
	}
	for _, st := range []string{
		"CREATE TABLE ft_data(id INTEGER PRIMARY KEY, block BLOB)",
		"CREATE TABLE ft_idx(segid, term, pgno, PRIMARY KEY(segid, term)) WITHOUT ROWID",
		docsizeSchema,
		"CREATE TABLE ft_config(k PRIMARY KEY, v) WITHOUT ROWID",
		"CREATE TABLE ft_content(id INTEGER PRIMARY KEY, c0)",
		"INSERT INTO ft_config VALUES('version',4)",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	tok := ftsDefaultTokenizer()
	pages, firstTerms, err := fts5PackSegmentInfo(terms, pageSize)
	if err != nil {
		t.Fatal(err)
	}
	for i, doc := range docs {
		rowid := int64(i + 1)
		if _, err := db.ExecArgs("INSERT INTO ft_content VALUES(?,?)", any(Int(rowid)), any(Text(doc[0]))); err != nil {
			t.Fatal(err)
		}
		counts := make([]int, len(doc))
		for c, text := range doc {
			counts[c] = len(tok.words(text))
		}
		if !columnsize0 {
			if _, err := db.ExecArgs("INSERT INTO ft_docsize VALUES(?,?)", any(Int(rowid)), any(Blob(fts5EncodeDocsize(counts)))); err != nil {
				t.Fatal(err)
			}
		}
	}
	avg := fts5EncodeAverages(int64(len(docs)), perColumn)
	if _, err := db.ExecArgs("INSERT INTO ft_data VALUES(1,?)", any(Blob(avg))); err != nil {
		t.Fatal(err)
	}
	structure := fts5EncodeStructure(1, []fts5EncodedSegment{{segid: 1, first: 1, last: len(pages)}})
	if _, err := db.ExecArgs("INSERT INTO ft_data VALUES(10,?)", any(Blob(structure))); err != nil {
		t.Fatal(err)
	}
	for i, pg := range pages {
		if _, err := db.ExecArgs("INSERT INTO ft_data VALUES(?,?)", any(Int(fts5SegmentRowid(1, i+1))), any(Blob(pg))); err != nil {
			t.Fatal(err)
		}
		if firstTerms[i] == "" {
			continue
		}
		if _, err := db.ExecArgs("INSERT INTO ft_idx VALUES(?,?,?)", any(Int(1)), any(Blob([]byte(firstTerms[i]))), any(Int(int64(2*(i+1))))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("PRAGMA writable_schema=ON"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO sqlite_master(type,name,tbl_name,rootpage,sql) VALUES('table','ft','ft',0,'" + virtualSQL + "')"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// The C library reads, searches and validates an index this engine wrote.
func TestFTSWriteCFormatIndex(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	t.Run("one page", func(t *testing.T) {
		path := filepath.Join(dir, "one.db")
		docs := [][]string{{"alpha beta"}, {"beta gamma"}, {"alpha delta"}}
		writeCFormatIndex(t, path, docs, fts5PageSize)
		out := runSQLite(t, path, "SELECT group_concat(rowid) FROM ft WHERE ft MATCH 'alpha';\n"+
			"SELECT group_concat(rowid) FROM ft WHERE ft MATCH 'beta';\n"+
			"SELECT count(*) FROM ft_content;\n"+
			"PRAGMA integrity_check;\n")
		if out != "1,3\n1,2\n3\nok\n" {
			t.Fatalf("C answered %q", out)
		}
	})

	t.Run("several pages", func(t *testing.T) {
		path := filepath.Join(dir, "many.db")
		var docs [][]string
		for i := 1; i <= 120; i++ {
			docs = append(docs, []string{"common word" + strconv.Itoa(i)})
		}
		writeCFormatIndex(t, path, docs, fts5PageSize)
		var script string
		for _, q := range []string{"word1", "word60", "word120", "comm*"} {
			script += "SELECT '" + q + "', count(*) FROM ft WHERE ft MATCH '" + q + "';\n"
		}
		script += "SELECT 'common', count(*) FROM ft WHERE ft MATCH 'common';\n"
		script += "PRAGMA integrity_check;\n"
		out := runSQLite(t, path, script)
		want := "word1|1\nword60|1\nword120|1\ncomm*|120\ncommon|120\nok\n"
		if out != want {
			t.Fatalf("C answered %q, want %q", out, want)
		}
		// This engine reads the same file through its C format reader.
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, c := range []struct{ q, want string }{
			{"SELECT count(*) FROM ft WHERE ft MATCH 'word100'", "1"},
			{"SELECT count(*) FROM ft WHERE ft MATCH 'word200'", "0"},
			{"SELECT count(*) FROM ft WHERE ft MATCH 'common'", "120"},
		} {
			if got := queryText(t, db, c.q); got != c.want+"\n" && got != c.want {
				t.Errorf("%s: got %q want %q", c.q, got, c.want)
			}
		}
	})
}
