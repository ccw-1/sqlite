package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAlterTableAddColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alter.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES (1,'one'),(2,'two')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN c TEXT DEFAULT 'x'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN d INT"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (3,'three','y',3)"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c,d FROM t ORDER BY a; PRAGMA table_info(t);")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|one|x|") || !strings.Contains(out, "3|three|y|3") || !strings.Contains(out, "c") {
		t.Fatalf("alter add:\n%s", out)
	}
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN c TEXT"); err == nil {
		t.Fatal("duplicate column accepted")
	}
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN n TEXT NOT NULL"); err == nil {
		t.Fatal("NOT NULL without default accepted on a non-empty table")
	}
}

func TestAlterTableAddStrictColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alter2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT) STRICT"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN b TEXT"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN c VARCHAR(10)"); err == nil {
		t.Fatal("invalid STRICT type accepted")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check;")
	if !strings.Contains(out, "ok") {
		t.Fatalf("strict alter:\n%s", out)
	}
}

func TestAlterTableRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rename.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, a TEXT UNIQUE, b INT);
CREATE INDEX ib ON t(b);
INSERT INTO t(a,b) VALUES ('one',1),('two',2);
ALTER TABLE t RENAME TO u;
`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("SELECT * FROM t"); err == nil {
		t.Fatal("old table name still readable")
	}
	rows, err := db.Query("SELECT id,a,b FROM u ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	if !strings.Contains(got, "1|one|1") || !strings.Contains(got, "2|two|2") {
		t.Fatalf("renamed data:\n%s", got)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT name FROM sqlite_master WHERE name IN ('u','ib','sqlite_autoindex_u_1'); SELECT name FROM sqlite_sequence;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "u") || !strings.Contains(out, "ib") || !strings.Contains(out, "sqlite_autoindex_u_1") || strings.Contains(out, "t|") {
		t.Fatalf("rename table:\n%s", out)
	}
	if _, err := db.Exec("INSERT INTO u(a,b) VALUES ('three',3)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(x INT)"); err != nil {
		t.Fatalf("old name not reusable: %v", err)
	}
}

func TestAlterTableRenameColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "renamecol.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT UNIQUE, c INT);
CREATE INDEX ic ON t(c);
INSERT INTO t VALUES (1,'one',1),(2,'two',2);
ALTER TABLE t RENAME COLUMN a TO id;
ALTER TABLE t RENAME COLUMN b TO name;
`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("SELECT a FROM t"); err == nil {
		t.Fatal("old column name still readable")
	}
	rows, err := db.Query("SELECT id,name,c FROM t ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	if !strings.Contains(got, "1|one|1") || !strings.Contains(got, "2|two|2") {
		t.Fatalf("renamed columns:\n%s", got)
	}
	if _, err := db.Exec("INSERT INTO t(id,name,c) VALUES (3,'three',3)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t(id,name,c) VALUES (4,'three',4)"); err == nil {
		t.Fatal("renamed UNIQUE column accepted duplicate")
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT id,name,c FROM t ORDER BY id; PRAGMA table_info(t); SELECT sql FROM sqlite_master WHERE name='t'; SELECT sql FROM sqlite_master WHERE name='sqlite_autoindex_t_1';")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3|three|3") || !strings.Contains(out, "name") || strings.Contains(out, "b TEXT") {
		t.Fatalf("rename column:\n%s", out)
	}
}

func TestAlterTableDropColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dropcol.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT); CREATE INDEX ib ON t(b); INSERT INTO t VALUES (1,'one',10),(2,'two',20)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE t DROP COLUMN c"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("SELECT c FROM t"); err == nil {
		t.Fatal("dropped column still readable")
	}
	if _, err := db.Exec("INSERT INTO t(a,b) VALUES (3,'three')"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM t ORDER BY a; PRAGMA table_info(t); SELECT sql FROM sqlite_master WHERE name='t';")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3|three") || strings.Contains(out, "c INT") {
		t.Fatalf("drop column:\n%s", out)
	}
	if _, err := db.Exec("ALTER TABLE t DROP COLUMN b"); err == nil {
		t.Fatal("indexed column dropped")
	}
	if _, err := db.Exec("ALTER TABLE t DROP COLUMN a"); err == nil {
		t.Fatal("primary key column dropped")
	}
}

func TestAlterDropColumnRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dropcol2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT UNIQUE, c INT CHECK (c > 0), d INT GENERATED ALWAYS AS (a + 1) VIRTUAL)"); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"a", "b"} {
		if _, err := db.Exec("ALTER TABLE t DROP COLUMN " + col); err == nil {
			t.Fatalf("dropped constrained column %s", col)
		}
	}
	if _, err := db.Exec("ALTER TABLE t DROP COLUMN c"); err != nil {
		t.Fatalf("drop column with its own check: %v", err)
	}
	if _, err := db.Exec("ALTER TABLE t DROP COLUMN d"); err != nil {
		t.Fatalf("drop generated column: %v", err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check;")
	if !strings.Contains(out, "ok") {
		t.Fatalf("drop refusals:\n%s", out)
	}
}
