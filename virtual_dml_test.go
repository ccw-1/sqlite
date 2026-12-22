package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Review finding F2: a bound parameter could not insert into a virtual table,
// because the parameterised path wrote the module's page 0 instead of letting the
// text path rewrite the statement. INSERT ... SELECT into a full text table also
// renamed the SELECT's own columns to the shadow table's c0, c1.
func TestVirtualTableParameterisedInsert(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "v.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{
		"CREATE VIRTUAL TABLE ft USING fts5(body)",
		"CREATE TABLE docs(body TEXT)",
		"INSERT INTO docs VALUES('d1'),('d2')",
		"CREATE VIRTUAL TABLE rt USING rtree(id, x1, x2)",
		"CREATE VIRTUAL TABLE z USING zipfile('" + filepath.Join(dir, "a.zip") + "')",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if _, err := db.ExecArgs("INSERT INTO ft(body) VALUES(?)", "alpha"); err != nil {
		t.Fatalf("fts insert with a parameter: %v", err)
	}
	// INSERT ... SELECT, with and without a column list, must keep the source
	// references as they are.
	if _, err := db.Exec("INSERT INTO ft(body) SELECT body FROM docs"); err != nil {
		t.Fatalf("fts INSERT ... SELECT with a column list: %v", err)
	}
	if _, err := db.Exec("INSERT INTO ft SELECT body FROM docs"); err != nil {
		t.Fatalf("fts INSERT ... SELECT: %v", err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft")); got != "5" {
		t.Fatalf("full text table holds %q rows, want 5", got)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'd1'")); got != "2" {
		t.Fatalf("MATCH 'd1' found %q rows, want 2", got)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*) FROM ft WHERE ft MATCH 'alpha'")); got != "1" {
		t.Fatalf("MATCH 'alpha' found %q rows, want 1", got)
	}
	// r-tree: a parameter list, a column list and an omitted rowid.
	if _, err := db.ExecArgs("INSERT INTO rt(id, x1, x2) VALUES(?,?,?)", 1, 0.0, 1.0); err != nil {
		t.Fatalf("rtree insert with parameters: %v", err)
	}
	if _, err := db.Exec("INSERT INTO rt(id, x1, x2) VALUES(3, 2.0, 3.0)"); err != nil {
		t.Fatalf("rtree insert with a column list: %v", err)
	}
	if _, err := db.Exec("INSERT INTO rt(x1, x2) VALUES(5.0, 6.0)"); err != nil {
		t.Fatalf("rtree insert without a rowid: %v", err)
	}
	if got := trimRows(queryText(t, db, "SELECT count(*), min(id) FROM rt")); got != "3|1" {
		t.Fatalf("r-tree holds %q, want 3 rows with the lowest id 1", got)
	}
	if _, err := db.ExecArgs("INSERT INTO z(name, data) VALUES(?,?)", "n.txt", []byte("x")); err != nil {
		t.Fatalf("zipfile insert with parameters: %v", err)
	}
	if got := trimRows(queryText(t, db, "SELECT name, length(data) FROM z")); got != "n.txt|1" {
		t.Fatalf("zipfile holds %q", got)
	}
}

// The same statements through database/sql, which always binds parameters.
func TestVirtualTableInsertThroughDriver(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dv.db")
	sdb, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	if _, err := sdb.Exec("CREATE VIRTUAL TABLE ft USING fts5(body)"); err != nil {
		t.Fatal(err)
	}
	if _, err := sdb.Exec("INSERT INTO ft(body) VALUES(?)", "through the driver"); err != nil {
		t.Fatalf("driver insert into fts5: %v", err)
	}
	var n int
	if err := sdb.QueryRow("SELECT count(*) FROM ft WHERE ft MATCH 'driver'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("MATCH through the driver found %d rows, want 1", n)
	}
}
