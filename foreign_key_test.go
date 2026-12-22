package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestForeignKeyEnforcement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fk.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
PRAGMA foreign_keys = ON;
CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT UNIQUE);
CREATE TABLE c(id INTEGER PRIMARY KEY, pid INT REFERENCES p(id), k TEXT, FOREIGN KEY(k) REFERENCES p(k));
INSERT INTO p VALUES (1,'one'),(2,'two');
INSERT INTO c VALUES (1,1,'one');
`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO c VALUES (2,9,'two')"); err == nil {
		t.Fatal("missing parent id accepted")
	}
	if _, err := db.Exec("INSERT INTO c VALUES (3,1,'missing')"); err == nil {
		t.Fatal("missing parent key accepted")
	}
	if _, err := db.Exec("INSERT INTO c VALUES (4,NULL,NULL)"); err != nil {
		t.Fatalf("NULL child key rejected: %v", err)
	}
	if _, err := db.Exec("DELETE FROM p WHERE id = 1"); err == nil {
		t.Fatal("parent delete with child accepted")
	}
	if _, err := db.Exec("UPDATE p SET id = 10 WHERE id = 1"); err == nil {
		t.Fatal("parent key update with child accepted")
	}
	if _, err := db.Exec("UPDATE c SET pid = 2, k = 'two' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM p WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT id,pid,k FROM c ORDER BY id;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|2|two") {
		t.Fatalf("foreign keys:\n%s", out)
	}
}

func TestForeignKeyOffByDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fk2.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE p(id INTEGER PRIMARY KEY); CREATE TABLE c(pid INT REFERENCES p(id)); INSERT INTO c VALUES (9)"); err != nil {
		t.Fatal(err)
	}
}

func TestForeignKeyActions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fka.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
PRAGMA foreign_keys = ON;
CREATE TABLE p(id INTEGER PRIMARY KEY);
CREATE TABLE c(id INTEGER PRIMARY KEY, pid INT REFERENCES p(id) ON DELETE CASCADE ON UPDATE CASCADE);
CREATE TABLE s(id INTEGER PRIMARY KEY, pid INT REFERENCES p(id) ON DELETE SET NULL);
INSERT INTO p VALUES (1),(2),(3);
INSERT INTO c VALUES (1,1);
INSERT INTO s VALUES (1,2);
`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE p SET id = 10 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT pid FROM c WHERE id = 1")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() || rows.Values()[0].Int != 10 {
		t.Fatalf("cascade update: %v", rows.Values())
	}
	rows.Close()
	if _, err := db.Exec("DELETE FROM p WHERE id = 10"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM p WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "SELECT count(*) FROM c; SELECT pid FROM s WHERE id = 1; PRAGMA integrity_check;")
	if !strings.Contains(out, "0") || !strings.Contains(out, "ok") || strings.Contains(out, "|2") {
		t.Fatalf("cascade delete/set null:\n%s", out)
	}
}

func TestForeignKeySetDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fkd.db")
	runSQLite(t, path, `
CREATE TABLE p(id INTEGER PRIMARY KEY);
CREATE TABLE c(pid INT DEFAULT 5 REFERENCES p(id) ON DELETE SET DEFAULT);
INSERT INTO p VALUES (1),(5);
INSERT INTO c VALUES (1);
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA foreign_keys = ON; DELETE FROM p WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "SELECT pid FROM c; PRAGMA integrity_check;")
	if !strings.Contains(out, "5") || !strings.Contains(out, "ok") {
		t.Fatalf("set default:\n%s", out)
	}
}

func TestForeignKeyActionsWithoutRowidChild(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fkwr.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
PRAGMA foreign_keys = ON;
CREATE TABLE p(id INTEGER PRIMARY KEY);
CREATE TABLE c(k TEXT PRIMARY KEY, pid INT REFERENCES p(id) ON DELETE CASCADE ON UPDATE CASCADE) WITHOUT ROWID;
INSERT INTO p VALUES (1);
INSERT INTO c VALUES ('a',1);
`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE p SET id = 10 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT pid FROM c WHERE k = 'a'")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() || rows.Values()[0].Int != 10 {
		t.Fatalf("without rowid cascade update: %v", rows.Values())
	}
	rows.Close()
	if _, err := db.Exec("DELETE FROM p WHERE id = 10"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "SELECT count(*) FROM c; PRAGMA integrity_check;")
	if !strings.Contains(out, "0") || !strings.Contains(out, "ok") {
		t.Fatalf("without rowid cascade delete:\n%s", out)
	}
}
