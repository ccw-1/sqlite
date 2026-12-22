package sqlite

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDumpVirtualTables checks that a dump replays the rows of a full text
// table and of an r-tree, which store their data in module shadow tables that
// a dump skips.
func TestDumpVirtualTables(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "a.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, ddl := range []string{
		"CREATE VIRTUAL TABLE ft USING fts5(body)",
		"INSERT INTO ft VALUES('alpha beta'),('gamma alpha')",
		"CREATE VIRTUAL TABLE vs USING fts5(body)",
		"INSERT INTO vs VALUES('delta epsilon')",
		"CREATE VIRTUAL TABLE r USING rtree(id, x1, x2, y1, y2)",
		"INSERT INTO r VALUES(1,0,1,0,1),(2,2,3,2,3)",
		"CREATE VIRTUAL TABLE cl USING fts5(body, content='')",
		"INSERT INTO cl VALUES('x y')",
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	var b strings.Builder
	if err := db.Dump(&b, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`INSERT INTO "ft"`, `INSERT INTO "vs"`, `INSERT INTO "r" VALUES`} {
		if !strings.Contains(b.String(), want) {
			t.Fatalf("dump has no %s:\n%s", want, b.String())
		}
	}
	reload, err := Create(filepath.Join(dir, "b.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reload.Close()
	if _, err := reload.Exec(b.String()); err != nil {
		t.Fatalf("reload: %v\n%s", err, b.String())
	}
	if got := queryText(t, reload, "SELECT body FROM ft ORDER BY rowid"); got != "alpha beta\ngamma alpha" {
		t.Fatalf("fts5 rows after reload: %q", got)
	}
	if got := queryText(t, reload, "SELECT body FROM ft WHERE ft MATCH 'alpha' ORDER BY rowid"); got != "alpha beta\ngamma alpha" {
		t.Fatalf("fts5 match after reload: %q", got)
	}
	if got := queryText(t, reload, "SELECT body FROM vs WHERE vs MATCH 'epsilon'"); got != "delta epsilon" {
		t.Fatalf("second fts5 table after reload: %q", got)
	}
	if got := queryText(t, reload, "SELECT id,x1 FROM r ORDER BY id"); got != "1|0.0\n2|2.0" {
		t.Fatalf("rtree rows after reload: %q", got)
	}
	// A contentless table keeps its text in the document table this engine
	// writes, so the dump restores it and searches keep working.
	if got := queryText(t, reload, "SELECT count(*) FROM cl"); got != "1" {
		t.Fatalf("contentless rows after reload: %q", got)
	}
	if got := queryText(t, reload, "SELECT count(*) FROM cl WHERE cl MATCH 'x'"); got != "1" {
		t.Fatalf("contentless match after reload: %q", got)
	}
}

// TestZipfileCreatesArchive checks that a zipfile table over a path that does
// not exist starts empty and creates the archive on the first write, which is
// what the C module does.
func TestZipfileCreatesArchive(t *testing.T) {
	dir := t.TempDir()
	arch := filepath.Join(dir, "a.zip")
	path := filepath.Join(dir, "z.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE VIRTUAL TABLE z USING zipfile('" + arch + "')"); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT count(*) FROM z"); got != "0" {
		t.Fatalf("rows in a missing archive: %q", got)
	}
	if _, err := db.Exec("INSERT INTO z(name,data) VALUES('a.txt','hello'),('dir/b.txt','world')"); err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT name, length(data) FROM z ORDER BY name"); got != "a.txt|5\ndir/b.txt|5" {
		t.Fatalf("rows: %q", got)
	}
	if _, err := db.Exec("DELETE FROM z WHERE name='a.txt'"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := os.Stat(arch); err != nil {
		t.Fatalf("archive was not created: %v", err)
	}
	zr, err := zip.OpenReader(arch)
	if err != nil {
		t.Fatalf("archive is not a valid zip: %v", err)
	}
	defer zr.Close()
	var names []string
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if f.Name == "dir/b.txt" && string(body) != "world" {
			t.Fatalf("entry body %q", body)
		}
		names = append(names, f.Name)
	}
	if strings.Join(names, ",") != "dir/b.txt" {
		t.Fatalf("entries after delete: %v", names)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := queryText(t, reopened, "SELECT name FROM z"); got != "dir/b.txt" {
		t.Fatalf("rows after reopen: %q", got)
	}
}
