package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestViewsReadAndInsteadOfInsert(t *testing.T) {
	path := filepath.Join(t.TempDir(), "view.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER);
INSERT INTO t VALUES (1,'one',1),(2,'two',0),(3,'three',2);
CREATE VIEW v AS SELECT a,b FROM t WHERE c>0;
CREATE VIEW vc(x,y) AS SELECT a,b FROM t;
CREATE TRIGGER vi INSTEAD OF INSERT ON v BEGIN INSERT INTO t VALUES (NEW.a,NEW.b,1); END;
`); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"SELECT * FROM v ORDER BY a", "SELECT * FROM vc ORDER BY x"} {
		rows, err := db.Query(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		got := rowsText(collect(t, rows))
		want := runSQLite(t, db.Path(), sql+"\n")
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", sql, got, want)
		}
	}
	if _, err := db.Insert("v", Int(4), Text("four")); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "4|four") {
		t.Fatalf("instead of insert:\n%s", out)
	}
}

func TestExistingViewInsteadOfTrigger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "view2.db")
	runSQLite(t, path, `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);
CREATE VIEW v AS SELECT a,b FROM t;
CREATE TRIGGER vi INSTEAD OF INSERT ON v BEGIN INSERT INTO t VALUES (NEW.a,NEW.b); END;
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Insert("v", Int(1), Text("x")); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|x") {
		t.Fatalf("existing view trigger:\n%s", out)
	}
}

func TestViewUpdateDeleteAndDrop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "view3.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER);
INSERT INTO t VALUES (1,'one',1),(2,'two',0),(3,'three',2);
CREATE VIEW v AS SELECT a,b FROM t WHERE c>0;
CREATE TRIGGER vu INSTEAD OF UPDATE ON v BEGIN UPDATE t SET b=NEW.b WHERE a=OLD.a; END;
CREATE TRIGGER vd INSTEAD OF DELETE ON v BEGIN DELETE FROM t WHERE a=OLD.a; END;
`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE v SET b='ONE' WHERE a=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM v WHERE a=3"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|ONE|1") || strings.Contains(out, "3|") {
		t.Fatalf("view update/delete:\n%s", out)
	}
	if _, err := db.Exec("DROP VIEW v"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("SELECT * FROM v"); err == nil {
		t.Fatal("dropped view is still readable")
	}
	if _, err := db.Exec("CREATE VIEW v AS SELECT a FROM t"); err != nil {
		t.Fatalf("recreate view: %v", err)
	}
}

func TestExistingViewUpdateDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "view4.db")
	runSQLite(t, path, `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);
CREATE VIEW v AS SELECT a,b FROM t;
CREATE TRIGGER vu INSTEAD OF UPDATE ON v BEGIN UPDATE t SET b=NEW.b WHERE a=OLD.a; END;
CREATE TRIGGER vd INSTEAD OF DELETE ON v BEGIN DELETE FROM t WHERE a=OLD.a; END;
INSERT INTO t VALUES (1,'one'),(2,'two');
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE v SET b='ONE' WHERE a=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM v WHERE a=2"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT a,b FROM t;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|ONE") || strings.Contains(out, "2|") {
		t.Fatalf("existing view update/delete:\n%s", out)
	}
}
